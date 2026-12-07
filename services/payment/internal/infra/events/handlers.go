package events

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog/log"
	"github.com/shopspring/decimal"
	repo "github.com/xerdin442/wayfare/services/payment/internal/infra/repository"
	"github.com/xerdin442/wayfare/services/payment/internal/secrets"
	"github.com/xerdin442/wayfare/shared/analytics"
	"github.com/xerdin442/wayfare/shared/contracts"
	"github.com/xerdin442/wayfare/shared/messaging"
	"github.com/xerdin442/wayfare/shared/models"
	"github.com/xerdin442/wayfare/shared/tracing"
	"github.com/xerdin442/wayfare/shared/types"
)

type PaymentEventsHandler struct {
	repo       *repo.PaymentRepository
	bus        messaging.MessageBus
	cache      *redis.Client
	env        *secrets.Secrets
	httpClient *http.Client
}

func NewPaymentEventsHandler(r *repo.PaymentRepository, b messaging.MessageBus, c *redis.Client, s *secrets.Secrets) *PaymentEventsHandler {
	return &PaymentEventsHandler{
		repo:       r,
		bus:        b,
		cache:      c,
		env:        s,
		httpClient: tracing.NewHttpClient(),
	}
}

func (h *PaymentEventsHandler) sendTransactionStatus(ctx context.Context, userID string, status types.PaymentStatus) error {
	var event messaging.AmqpEvent
	if status == types.PaymentStatusSuccess {
		event = messaging.PaymentEventSuccess
	} else {
		event = messaging.PaymentEventFailed
	}

	gatewayData, err := json.Marshal(contracts.WebsocketMessage{
		Type: string(event),
	})
	if err != nil {
		return fmt.Errorf("failed to parse gateway queue payload: %v", err)
	}

	if err := h.bus.PublishMessage(
		ctx,
		messaging.GatewayExchange,
		messaging.AmqpEvent(fmt.Sprintf("user.%s", userID)),
		messaging.AmqpMessage{Data: gatewayData},
	); err != nil {
		return fmt.Errorf("failed to publish %s event: %v", event, err)
	}

	return nil
}

func (h *PaymentEventsHandler) markTripAsCompleted(ctx context.Context, p *messaging.TripUpdateQueuePayload) error {
	tripServiceData, err := json.Marshal(messaging.TripUpdateQueuePayload{
		TripID:       p.TripID,
		Rating:       p.Rating,
		RiderComment: p.RiderComment,
		DriverTip:    p.DriverTip,
		CashPayment:  p.CashPayment,
	})
	if err != nil {
		return fmt.Errorf("failed to marshal trip_update queue payload")
	}

	if err := h.bus.PublishMessage(
		ctx,
		messaging.ServicesExchange,
		messaging.TripCmdCompleted,
		messaging.AmqpMessage{Data: tripServiceData},
	); err != nil {
		return fmt.Errorf("failed to publish %s event", messaging.TripCmdCompleted)
	}

	return nil
}

func (h *PaymentEventsHandler) calculateTransferFee(amount int64) int64 {
	var fee int64
	switch {
	case amount <= 500000:
		fee = 1000
	case amount > 500000 && amount <= 5000000:
		fee = 2500
	case amount > 5000000:
		fee = 5000
	}

	if amount >= 1000000 {
		fee += 5000 // stamp duty
	}

	return fee
}

func (h *PaymentEventsHandler) checkTransferRetries(ctx context.Context, recipientCode string) error {
	transactions, err := h.repo.GetRecentPayoutTransactions(ctx, recipientCode)
	if err != nil {
		return err
	}

	if len(transactions) >= 2 {
		// Send email
	}

	return nil
}

func (h *PaymentEventsHandler) HandleWebhook(ctx context.Context, p messaging.AmqpDeliveryPayload) error {
	var msg messaging.AmqpMessage
	if err := json.Unmarshal(p.Body, &msg); err != nil {
		return fmt.Errorf("failed to unmarshal message from %s event: %v", p.RoutingKey, err)
	}

	var payload messaging.PaymentWebhookPayload
	if err := json.Unmarshal(msg.Data, &payload); err != nil {
		return fmt.Errorf("failed to unmarshal payload from %s event: %v", p.RoutingKey, err)
	}

	var tripServicePayload *messaging.TripUpdateQueuePayload
	var tripEvent *models.TripEventModel
	var updatedStatus types.PaymentStatus
	var returnsResetDriverID string

	switch payload.Provider {
	case types.ProviderPaystack:
		webhook := payload.PaystackWebhook
		recipientCode := webhook.Data.Recipient.RecipientCode

		var metadata contracts.PaymentMetadata
		// Transfer events carry no metadata; only charge events need it.
		if strings.HasPrefix(webhook.Event, "charge.") {
			if err := json.Unmarshal([]byte(webhook.Data.Metadata), &metadata); err != nil {
				return fmt.Errorf("failed to unmarshal Paystack webhook metadata")
			}
		}

		transaction, err := h.repo.GetTransactionByID(ctx, webhook.Data.Reference)
		if err != nil {
			log.Warn().Err(err).Msg("Invalid transaction reference from Paystack webhook")
			return err
		}

		// Idempotent processing to skip settled transactions
		if transaction.Status != types.PaymentStatusPending {
			return nil
		}

		if transaction.Amount == webhook.Data.Amount {
			switch webhook.Data.Status {
			case string(types.PaymentStatusSuccess):
				updatedStatus = types.PaymentStatusSuccess

				// Reset driver's pending payout after confirmation
				if webhook.Event == "transfer.success" {
					data, err := json.Marshal(messaging.DriverUpdateQueuePayload{
						RecipientCode: recipientCode,
					})
					if err != nil {
						return fmt.Errorf("failed to marshal driver_update queue payload")
					}

					if err := h.bus.PublishMessage(
						ctx,
						messaging.ServicesExchange,
						messaging.DriverCmdDetailsUpdate,
						messaging.AmqpMessage{Data: data},
					); err != nil {
						return fmt.Errorf("failed to publish %s event", messaging.DriverCmdDetailsUpdate)
					}
				}
			case string(types.PaymentStatusFailed):
				updatedStatus = types.PaymentStatusFailed
			case string(types.PaymentStatusReversed):
				updatedStatus = types.PaymentStatusReversed
			}

			if strings.HasPrefix(webhook.Event, "transfer.") {
				if err := h.checkTransferRetries(ctx, recipientCode); err != nil {
					log.Error().Err(err).Str("recipient", recipientCode).Msg("Error checking transfer retries")
				}
			}
		} else {
			return fmt.Errorf("invalid Paystack webhook payload")
		}

		if err := h.repo.UpdateTransaction(
			ctx,
			transaction.ID.Hex(),
			updatedStatus,
			types.ProviderPaystack,
		); err != nil {
			return err
		}

		if updatedStatus == types.PaymentStatusSuccess &&
			transaction.Type == types.TransactionReturns &&
			!transaction.DriverID.IsZero() {
			returnsResetDriverID = transaction.DriverID.Hex()
		}

		if strings.HasPrefix(webhook.Event, "charge.") {
			// Send transaction status to rider
			if err := h.sendTransactionStatus(ctx, metadata.UserID, updatedStatus); err != nil {
				log.Warn().Err(err).Str("txn_id", transaction.ID.Hex()).Msg("Failed to send transaction status to rider")
			}

			if updatedStatus == types.PaymentStatusSuccess && metadata.TripID != "" {
				tripServicePayload = &messaging.TripUpdateQueuePayload{
					TripID:         metadata.TripID,
					RiderComment:   metadata.RiderComment,
					Rating:         metadata.TripRating,
					DriverTip:      metadata.DriverTip,
					TransactionFee: webhook.Data.ProcessingFee,
				}
			}
		}

		tripEvent = &models.TripEventModel{
			TransactionRef:  webhook.Data.Reference,
			PaymentProvider: payload.Provider,
			PaymentStatus:   updatedStatus,
			Amount:          decimal.New(transaction.Amount, -2),
			TransactionType: transaction.Type,
			TransactionFee:  decimal.New(webhook.Data.ProcessingFee, -2),
		}

	case types.ProviderFlutterwave:
		webhook := payload.FlutterwaveWebhook
		metadata := webhook.Data.Meta

		paidAmount := int64(webhook.Data.Amount * 100)
		txnFee := int64(webhook.Data.ProcessingFee * 100)

		transaction, err := h.repo.GetTransactionByID(ctx, webhook.Data.TxRef)
		if err != nil {
			return err
		}

		// Idempotent processing to skip settled transactions
		if transaction.Status != types.PaymentStatusPending {
			return nil
		}

		if transaction.Amount == paidAmount && webhook.Event == "charge.completed" {
			switch webhook.Data.Status {
			case "successful":
				updatedStatus = types.PaymentStatusSuccess
			case "failed":
				updatedStatus = types.PaymentStatusFailed
			}
		} else {
			return fmt.Errorf("invalid Flutterwave webhook payload")
		}

		if err := h.repo.UpdateTransaction(
			ctx,
			transaction.ID.Hex(),
			updatedStatus,
			types.ProviderFlutterwave,
		); err != nil {
			return err
		}

		if updatedStatus == types.PaymentStatusSuccess &&
			transaction.Type == types.TransactionReturns &&
			!transaction.DriverID.IsZero() {
			returnsResetDriverID = transaction.DriverID.Hex()
		}

		// Send transaction status to rider
		if err := h.sendTransactionStatus(ctx, metadata.UserID, updatedStatus); err != nil {
			log.Warn().Err(err).Str("txn_id", transaction.ID.Hex()).Msg("Failed to send transaction status to rider")
		}

		if updatedStatus == types.PaymentStatusSuccess {
			tripServicePayload = &messaging.TripUpdateQueuePayload{
				TripID:         metadata.TripID,
				RiderComment:   metadata.RiderComment,
				Rating:         metadata.TripRating,
				DriverTip:      metadata.DriverTip,
				TransactionFee: txnFee,
			}
		}

		tripEvent = &models.TripEventModel{
			TransactionRef:  webhook.Data.TxRef,
			PaymentProvider: payload.Provider,
			PaymentStatus:   updatedStatus,
			Amount:          decimal.NewFromInt(paidAmount),
			TransactionType: transaction.Type,
			TransactionFee:  decimal.NewFromInt(txnFee),
		}

	default:
		log.Warn().Str("provider", string(payload.Provider)).Msg("Webhook received from unknown payment provider")
		return fmt.Errorf("Unknown payment provider: %s", payload.Provider)
	}

	// A successful returns payment clears the driver's outstanding balance.
	if returnsResetDriverID != "" {
		data, err := json.Marshal(messaging.DriverUpdateQueuePayload{
			DriverID:                returnsResetDriverID,
			OutstandingReturnsReset: true,
		})
		if err != nil {
			return fmt.Errorf("failed to marshal driver_update queue payload")
		}

		if err := h.bus.PublishMessage(
			ctx,
			messaging.ServicesExchange,
			messaging.DriverCmdDetailsUpdate,
			messaging.AmqpMessage{Data: data},
		); err != nil {
			return fmt.Errorf("failed to publish %s event", messaging.DriverCmdDetailsUpdate)
		}
	}

	if tripServicePayload != nil {
		if err := h.markTripAsCompleted(ctx, tripServicePayload); err != nil {
			return err
		}
	}

	if tripEvent != nil {
		if err := analytics.SendEvent(ctx, h.bus, tripEvent); err != nil {
			return err
		}
	}

	return nil
}

func (h *PaymentEventsHandler) HandleCashPayment(ctx context.Context, p messaging.AmqpDeliveryPayload) error {
	var msg messaging.AmqpMessage
	if err := json.Unmarshal(p.Body, &msg); err != nil {
		return fmt.Errorf("Failed to unmarshal message from %s event: %v", p.RoutingKey, err)
	}

	var payload messaging.CashPaymentPayload
	if err := json.Unmarshal(msg.Data, &payload); err != nil {
		return fmt.Errorf("Failed to unmarshal payload from %s event: %v", p.RoutingKey, err)
	}

	var txnID string

	// Check for pending transaction
	existingTxn, err := h.repo.GetTransactionByFilterID(ctx, payload.TripID)
	if err != nil {
		return err
	}

	// Idempotent processing to skip settled transactions
	if existingTxn.Status != types.PaymentStatusPending {
		return nil
	}

	if existingTxn != nil {
		// Update existing transaction
		txnID = existingTxn.ID.Hex()
		if err := h.repo.UpdateTransaction(ctx, txnID, types.PaymentStatusSuccess, ""); err != nil {
			return err
		}
	} else {
		// Create new checkout transaction
		txnID, err = h.repo.CreateTransaction(ctx, &repo.CreateTransactionData{
			TripID: payload.TripID,
			Amount: payload.Amount,
			Type:   types.TransactionRideFare,
		})
		if err != nil {
			return err
		}

		// Set transaction status
		if err := h.repo.UpdateTransaction(ctx, txnID, types.PaymentStatusSuccess, ""); err != nil {
			return err
		}
	}

	// Send transaction status to rider
	if err := h.sendTransactionStatus(ctx, payload.RiderID, types.PaymentStatusSuccess); err != nil {
		log.Warn().Err(err).Msg("Failed to send transaction status to rider")
	}

	// Mark trip as completed
	tripServicePayload := &messaging.TripUpdateQueuePayload{
		TripID:      payload.TripID,
		CashPayment: true,
	}
	if err := h.markTripAsCompleted(ctx, tripServicePayload); err != nil {
		return err
	}

	// Update analytics
	tripEvent := &models.TripEventModel{
		TransactionRef:  txnID,
		PaymentProvider: "none",
		PaymentStatus:   types.PaymentStatusSuccess,
		Amount:          decimal.New(payload.Amount, -2),
		TransactionType: types.TransactionRideFare,
	}
	if err := analytics.SendEvent(ctx, h.bus, tripEvent); err != nil {
		return err
	}

	return nil
}

func (h *PaymentEventsHandler) HandleDriverPayout(ctx context.Context, p messaging.AmqpDeliveryPayload) error {
	var msg messaging.AmqpMessage
	if err := json.Unmarshal(p.Body, &msg); err != nil {
		return fmt.Errorf("failed to unmarshal message from %s event: %v", p.RoutingKey, err)
	}

	var payoutPayload messaging.DriverPayoutPayload
	if err := json.Unmarshal(msg.Data, &payoutPayload); err != nil {
		return fmt.Errorf("failed to unmarshal payload from %s event: %v", p.RoutingKey, err)
	}

	// Check payment gateway status
	gatewayStatusKey := "gateway:paystack:status"
	n, err := h.cache.Exists(ctx, gatewayStatusKey).Result()
	if err != nil {
		return fmt.Errorf("failed to fetch gateway status from cache")
	}

	if n > 0 {
		log.Error().Msg("Failed to process driver payout. Paystack API is currently unavailable")
		return fmt.Errorf("payment gateway is currently unavailable")
	}

	// Create payout transactions
	var txnData []repo.CreateTransactionData
	for _, d := range payoutPayload.Drivers {
		txnFee := h.calculateTransferFee(d.Amount)
		txnData = append(txnData, repo.CreateTransactionData{
			DriverRecipientCode: d.RecipientCode,
			Amount:              d.Amount - txnFee,
			Type:                types.TransactionPayout,
			TransferFee:         txnFee,
		})
	}

	txnIDs, err := h.repo.CreateBatchTransactions(ctx, txnData)
	if err != nil {
		return err
	}

	// Configure bulk transfer payload
	var transfers []*contracts.TransferDetails
	for i, d := range payoutPayload.Drivers {
		txnFee := h.calculateTransferFee(d.Amount)
		transfers = append(transfers, &contracts.TransferDetails{
			Amount:    d.Amount - txnFee,
			Recipient: d.RecipientCode,
			Reference: txnIDs[i],
			Reason:    "WAYFARE INC. - Driver Payout",
		})
	}

	transferPayload, err := json.Marshal(contracts.BulkTransferPayload{
		Currency:  "NGN",
		Source:    "balance",
		Transfers: transfers,
	})
	if err != nil {
		return fmt.Errorf("failed to marshal bulk transfer payload. %s", err.Error())
	}

	// Configure request details
	req, err := http.NewRequestWithContext(
		ctx,
		"POST",
		h.env.PaystackApiUrl+"/transfer/bulk",
		bytes.NewBuffer(transferPayload),
	)
	if err != nil {
		return fmt.Errorf("failed to configure bulk transfer request. %s", err.Error())
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+h.env.PaystackSecretKey)

	response, err := h.httpClient.Do(req)
	if err != nil {
		log.Error().Err(err).Msg("Error sending bulk transfer request to Paystack API")
		return fmt.Errorf("failed to send bulk transfer request")
	}
	defer response.Body.Close()

	if response.StatusCode >= 500 {
		// Mark payment gateway as unavailable
		if err := h.cache.Set(ctx, gatewayStatusKey, "unavailable", 30*time.Minute).Err(); err != nil {
			log.Error().Err(err).Msg("Error setting gateway status")
		}

		// Update all newly created payout transactions
		if err := h.repo.UpdateBatchTransactions(ctx, txnIDs, types.PaymentStatusAborted, types.ProviderPaystack); err != nil {
			return err
		}

		// Update analytics
		for _, t := range transfers {
			tripEvent := &models.TripEventModel{
				TransactionRef:  t.Reference,
				PaymentProvider: types.ProviderPaystack,
				PaymentStatus:   types.PaymentStatusAborted,
				Amount:          decimal.New(t.Amount, -2),
				TransactionType: types.TransactionPayout,
			}
			if err := analytics.SendEvent(ctx, h.bus, tripEvent); err != nil {
				return err
			}
		}

		return fmt.Errorf("payment gateway is currently unavailable")
	}

	// 15-sec wait to handle queue retries and Paystack API rate limits
	time.Sleep(15 * time.Second)

	return nil
}
