package events

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog/log"
	"github.com/shopspring/decimal"
	repo "github.com/xerdin442/wayfare/services/payment/internal/infra/repository"
	"github.com/xerdin442/wayfare/services/payment/internal/secrets"
	"github.com/xerdin442/wayfare/services/payment/internal/telemetry"
	"github.com/xerdin442/wayfare/shared/analytics"
	"github.com/xerdin442/wayfare/shared/contracts"
	"github.com/xerdin442/wayfare/shared/messaging"
	"github.com/xerdin442/wayfare/shared/models"
	"github.com/xerdin442/wayfare/shared/tracing"
	"github.com/xerdin442/wayfare/shared/types"
)

type paymentRepository interface {
	GetTransactionByID(ctx context.Context, txnId string) (*models.TransactionModel, error)
	HasSuccessfulTransaction(ctx context.Context, tripId string) (bool, error)
	CreateTransaction(ctx context.Context, data *repo.CreateTransactionData) (string, error)
	UpdateTransaction(ctx context.Context, txnId string, status types.PaymentStatus, provider types.PaymentProvider) error
	MarkPayoutReversed(ctx context.Context, txnId string, provider types.PaymentProvider) error
	CreatePayoutTransactions(ctx context.Context, data []repo.CreateTransactionData) ([]string, error)
	UpdateBatchTransactions(ctx context.Context, txnIDs []string, status types.PaymentStatus, provider types.PaymentProvider) error
	GetRecentPayoutTransactions(ctx context.Context, recipientCode string) ([]*models.TransactionModel, error)
	GetPendingPayoutTransactions(ctx context.Context, recipientCodes []string) ([]*models.TransactionModel, error)
}

type paymentCache interface {
	Exists(ctx context.Context, keys ...string) *redis.IntCmd
	Set(ctx context.Context, key string, value interface{}, expiration time.Duration) *redis.StatusCmd
}

type PaymentEventsHandler struct {
	repo       paymentRepository
	bus        messaging.MessageBus
	cache      paymentCache
	env        *secrets.Secrets
	httpClient *http.Client
}

func NewPaymentEventsHandler(r paymentRepository, b messaging.MessageBus, c paymentCache, s *secrets.Secrets) *PaymentEventsHandler {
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
	tripServiceData, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("failed to marshal trip_update queue payload")
	}

	if err := h.bus.PublishMessage(
		ctx,
		messaging.ServicesExchange,
		messaging.TripCmdCompleted,
		messaging.AmqpMessage{Data: tripServiceData},
	); err != nil {
		return fmt.Errorf("failed to publish %s event: %w", messaging.TripCmdCompleted, err)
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

func transactionExpectedAmount(transaction *models.TransactionModel) int64 {
	if transaction.ExpectedAmount > 0 {
		return transaction.ExpectedAmount
	}
	return transaction.Amount
}

func (h *PaymentEventsHandler) verifyFlutterwaveTransaction(ctx context.Context, transactionID, expectedAmount int64, txRef string) (bool, error) {
	if transactionID == 0 {
		return false, fmt.Errorf("flutterwave webhook is missing the transaction id")
	}

	url := fmt.Sprintf("%s/transactions/%d/verify", h.env.FlutterwaveApiUrl, transactionID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+h.env.FlutterwaveSecretKey)

	response, err := h.httpClient.Do(req)
	if err != nil {
		return false, err
	}
	defer response.Body.Close()

	body, err := io.ReadAll(response.Body)
	if err != nil {
		return false, err
	}

	if response.StatusCode >= 500 {
		return false, fmt.Errorf("flutterwave verification failed: gateway unavailable")
	}
	if response.StatusCode >= 400 {
		log.Error().
			Int("http_status", response.StatusCode).
			Str("tx_ref", txRef).
			Msg("Flutterwave transaction verification was rejected")
		return false, nil
	}

	var verification contracts.FlutterwaveVerificationResponse
	if err := json.Unmarshal(body, &verification); err != nil {
		return false, err
	}

	if verification.Status != "success" || verification.Data.Status != "successful" {
		return false, nil
	}
	if verification.Data.TxRef != txRef || verification.Data.Currency != contracts.CurrencyNGN {
		return false, nil
	}
	if int64(math.Round(verification.Data.Amount*100)) != expectedAmount {
		return false, nil
	}

	return true, nil
}

func (h *PaymentEventsHandler) checkTransferRetries(ctx context.Context, recipientCode string) error {
	transactions, err := h.repo.GetRecentPayoutTransactions(ctx, recipientCode)
	if err != nil {
		return err
	}

	if len(transactions) >= 2 {
		// No email provider is configured; surface the repeated attempts as an alert.
		log.Warn().
			Str("recipient_code", recipientCode).
			Int("recent_payouts", len(transactions)).
			Msg("multiple payout attempts for the same recipient in the last 5 hours; manual review required")
	}

	return nil
}

func (h *PaymentEventsHandler) publishDriverUpdate(ctx context.Context, p messaging.DriverUpdateQueuePayload) error {
	data, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("failed to marshal driver_update queue payload")
	}

	if err := h.bus.PublishMessage(
		ctx,
		messaging.ServicesExchange,
		messaging.DriverCmdDetailsUpdate,
		messaging.AmqpMessage{Data: data},
	); err != nil {
		return fmt.Errorf("failed to publish %s event: %w", messaging.DriverCmdDetailsUpdate, err)
	}

	return nil
}

func (h *PaymentEventsHandler) HandleWebhook(ctx context.Context, p messaging.AmqpDeliveryPayload) error {
	var payload messaging.PaymentWebhookPayload
	if err := messaging.DecodePayload(p, &payload); err != nil {
		return err
	}

	switch {
	case payload.Provider == types.ProviderPaystack && payload.PaystackWebhook != nil:
		return h.handlePaystackWebhook(ctx, payload.PaystackWebhook)
	case payload.Provider == types.ProviderFlutterwave && payload.FlutterwaveWebhook != nil:
		return h.handleFlutterwaveWebhook(ctx, payload.FlutterwaveWebhook)
	default:
		log.Warn().Str("provider", string(payload.Provider)).Msg("Webhook received from unknown payment provider")
		return messaging.Permanent(fmt.Errorf("unknown payment provider or missing webhook: %s", payload.Provider))
	}
}

func (h *PaymentEventsHandler) handlePaystackWebhook(ctx context.Context, webhook *contracts.PaystackWebhookPayload) error {
	transaction, err := h.repo.GetTransactionByID(ctx, webhook.Data.Reference)
	if err != nil {
		log.Warn().Err(err).Msg("Invalid transaction reference from Paystack webhook")
		return err
	}

	// Idempotent processing to skip settled transactions. A bank can still send back
	// a payout that was reported as successful.
	reversal := isPayoutReversal(webhook, transaction)
	if transaction.Status != types.PaymentStatusPending && !reversal {
		return nil
	}

	if transactionExpectedAmount(transaction) != webhook.Data.Amount {
		return fmt.Errorf("invalid Paystack webhook payload: amount does not match transaction %s", webhook.Data.Reference)
	}

	if reversal {
		return h.reversePayout(ctx, transaction, webhook.Data.ProcessingFee)
	}

	var updatedStatus types.PaymentStatus
	switch webhook.Data.Status {
	case string(types.PaymentStatusSuccess):
		updatedStatus = types.PaymentStatusSuccess
	case string(types.PaymentStatusFailed):
		updatedStatus = types.PaymentStatusFailed
	case string(types.PaymentStatusReversed):
		updatedStatus = types.PaymentStatusReversed
	default:
		log.Warn().
			Str("event", webhook.Event).
			Str("status", webhook.Data.Status).
			Msg("ignoring unsupported Paystack payment status")
		return nil
	}

	if strings.HasPrefix(webhook.Event, "transfer.") {
		return h.settlePayout(ctx, transaction, updatedStatus, webhook.Data.ProcessingFee)
	}

	return h.settleCharge(ctx, transaction, types.ProviderPaystack, updatedStatus, webhook.Data.Metadata.PaymentMetadata, webhook.Data.ProcessingFee)
}

func (h *PaymentEventsHandler) handleFlutterwaveWebhook(ctx context.Context, webhook *contracts.FlutterwaveWebhookPayload) error {
	transaction, err := h.repo.GetTransactionByID(ctx, webhook.Data.TxRef)
	if err != nil {
		return err
	}

	// Idempotent processing to skip settled transactions
	if transaction.Status != types.PaymentStatusPending {
		return nil
	}

	expectedAmount := transactionExpectedAmount(transaction)
	if webhook.Event != "charge.completed" || int64(math.Round(webhook.Data.Amount*100)) != expectedAmount {
		return fmt.Errorf("invalid Flutterwave webhook payload for transaction %s", webhook.Data.TxRef)
	}

	var updatedStatus types.PaymentStatus
	switch webhook.Data.Status {
	case "successful":
		verified, err := h.verifyFlutterwaveTransaction(ctx, webhook.Data.ID, expectedAmount, webhook.Data.TxRef)
		if err != nil {
			return err
		}
		if verified {
			updatedStatus = types.PaymentStatusSuccess
		} else {
			log.Warn().Str("tx_ref", webhook.Data.TxRef).Msg("Flutterwave transaction could not be verified")
			updatedStatus = types.PaymentStatusFailed
		}
	case "failed":
		updatedStatus = types.PaymentStatusFailed
	default:
		log.Warn().
			Str("event", webhook.Event).
			Str("status", webhook.Data.Status).
			Msg("ignoring unsupported Flutterwave payment status")
		return nil
	}

	txnFee := int64(math.Round(webhook.Data.ProcessingFee * 100))
	return h.settleCharge(ctx, transaction, types.ProviderFlutterwave, updatedStatus, contracts.PaymentMetadata{}, txnFee)
}

// settlePayout records the result of a driver transfer. A successful transfer is taken
// off the driver's pending payout; a failed one is retried by the next payout run.
func (h *PaymentEventsHandler) settlePayout(ctx context.Context, transaction *models.TransactionModel, status types.PaymentStatus, fee int64) error {
	recipientCode := transaction.DriverRecipientCode

	if status == types.PaymentStatusSuccess {
		if err := h.confirmPayout(ctx, transaction); err != nil {
			return err
		}
	}

	if err := h.repo.UpdateTransaction(ctx, transaction.ID.Hex(), status, types.ProviderPaystack); err != nil {
		return err
	}
	telemetry.RecordSettled(ctx, transaction.Type, types.ProviderPaystack, status, 1)

	if err := h.checkTransferRetries(ctx, recipientCode); err != nil {
		log.Error().Err(err).Str("recipient", recipientCode).Msg("Error checking transfer retries")
	}

	return h.sendPayoutSettlement(ctx, transaction, status, fee)
}

func (h *PaymentEventsHandler) sendPayoutSettlement(ctx context.Context, transaction *models.TransactionModel, status types.PaymentStatus, fee int64) error {
	return analytics.SendEvent(ctx, h.bus, &models.TripEventModel{
		TransactionRef:  transaction.ID.Hex(),
		PaymentProvider: types.ProviderPaystack,
		PaymentStatus:   status,
		Amount:          decimal.New(transaction.Amount, -2),
		TransactionType: transaction.Type,
		TransactionFee:  decimal.New(fee, -2),
	})
}

// confirmPayout takes a payout off the driver's pending balance.
func (h *PaymentEventsHandler) confirmPayout(ctx context.Context, transaction *models.TransactionModel) error {
	confirmation := messaging.DriverUpdateQueuePayload{
		RecipientCode: transaction.DriverRecipientCode,
		PayoutAmount:  transaction.Amount + transaction.TransferFee,
		PayoutSeq:     transaction.PayoutSeq,
	}
	if !transaction.DriverID.IsZero() {
		confirmation.DriverID = transaction.DriverID.Hex()
	}

	return h.publishDriverUpdate(ctx, confirmation)
}

// isPayoutReversal reports whether the webhook sends back a payout that has been, or
// may be about to be, taken off the driver's balance. An unnumbered payout that is
// still pending is left to settlePayout, because its confirmation can't be repeated safely.
func isPayoutReversal(webhook *contracts.PaystackWebhookPayload, transaction *models.TransactionModel) bool {
	if !strings.HasPrefix(webhook.Event, "transfer.") ||
		webhook.Data.Status != string(types.PaymentStatusReversed) ||
		transaction.Type != types.TransactionPayout ||
		transaction.ReversedAt != nil {
		return false
	}

	return transaction.Status == types.PaymentStatusSuccess ||
		(transaction.Status == types.PaymentStatusPending && transaction.PayoutSeq != nil)
}

// reversePayout returns the money to the driver's pending balance under a new payout
// number. The driver service applies the confirmation and the reversal once each, in
// any order, so this is safe to repeat or to run alongside the success webhook.
func (h *PaymentEventsHandler) reversePayout(ctx context.Context, transaction *models.TransactionModel, fee int64) error {
	// The success webhook hasn't been processed, so close the payout number first
	if transaction.Status == types.PaymentStatusPending {
		if err := h.confirmPayout(ctx, transaction); err != nil {
			return err
		}
	}

	txnID := transaction.ID.Hex()
	reversal := messaging.PayoutReversalPayload{
		RecipientCode: transaction.DriverRecipientCode,
		Amount:        transaction.Amount + transaction.TransferFee,
		Reference:     txnID,
	}
	if !transaction.DriverID.IsZero() {
		reversal.DriverID = transaction.DriverID.Hex()
	}

	data, err := json.Marshal(reversal)
	if err != nil {
		return fmt.Errorf("failed to marshal payout reversal payload: %w", err)
	}
	if err := h.bus.PublishMessage(
		ctx,
		messaging.ServicesExchange,
		messaging.DriverCmdPayoutReversed,
		messaging.AmqpMessage{Data: data},
	); err != nil {
		return fmt.Errorf("failed to publish %s event: %w", messaging.DriverCmdPayoutReversed, err)
	}

	if err := h.repo.MarkPayoutReversed(ctx, txnID, types.ProviderPaystack); err != nil {
		return err
	}
	telemetry.RecordSettled(ctx, transaction.Type, types.ProviderPaystack, types.PaymentStatusReversed, 1)

	log.Warn().
		Str("txn_id", txnID).
		Str("recipient_code", transaction.DriverRecipientCode).
		Msg("Payout was reversed; returning it to the driver's pending balance")

	return h.sendPayoutSettlement(ctx, transaction, types.PaymentStatusReversed, fee)
}

// settleCharge records the result of a checkout. The trip, driver and tip come
// from the stored transaction; the metadata only supplies the rating and comment.
// checkoutDetails returns who paid and how they rated the trip. Checkouts opened before
// these were stored on the transaction only have them in the provider's metadata.
func checkoutDetails(transaction *models.TransactionModel, metadata contracts.PaymentMetadata) contracts.PaymentMetadata {
	switch {
	case !transaction.UserID.IsZero():
		metadata.UserID = transaction.UserID.Hex()
		metadata.TripRating = int64(transaction.TripRating)
		metadata.RiderComment = transaction.RiderComment
	case metadata.UserID == "" && !transaction.DriverID.IsZero():
		metadata.UserID = transaction.DriverID.Hex()
	}
	return metadata
}

func (h *PaymentEventsHandler) settleCharge(
	ctx context.Context,
	transaction *models.TransactionModel,
	provider types.PaymentProvider,
	status types.PaymentStatus,
	metadata contracts.PaymentMetadata,
	fee int64,
) error {
	txnID := transaction.ID.Hex()
	details := checkoutDetails(transaction, metadata)

	tip := transactionExpectedAmount(transaction) - transaction.Amount

	// Sent before the transaction is settled, because a retry skips settled transactions.
	// Repeating either message has no further effect.
	if status == types.PaymentStatusSuccess {
		switch {
		case transaction.Type == types.TransactionReturns && !transaction.DriverID.IsZero():
			// A successful returns payment clears the driver's outstanding balance.
			if err := h.publishDriverUpdate(ctx, messaging.DriverUpdateQueuePayload{
				DriverID:                transaction.DriverID.Hex(),
				OutstandingReturnsReset: true,
			}); err != nil {
				return err
			}

		case transaction.Type == types.TransactionRideFare && !transaction.TripID.IsZero():
			if err := h.markTripAsCompleted(ctx, &messaging.TripUpdateQueuePayload{
				TripID:         transaction.TripID.Hex(),
				RiderComment:   details.RiderComment,
				Rating:         details.TripRating,
				DriverTip:      tip,
				TransactionFee: fee,
			}); err != nil {
				return err
			}
		}
	}

	if err := h.repo.UpdateTransaction(ctx, txnID, status, provider); err != nil {
		return err
	}
	telemetry.RecordSettled(ctx, transaction.Type, provider, status, 1)

	if details.UserID != "" {
		if err := h.sendTransactionStatus(ctx, details.UserID, status); err != nil {
			log.Warn().Err(err).Str("txn_id", txnID).Msg("Failed to send transaction status to user")
		}
	}

	return analytics.SendEvent(ctx, h.bus, &models.TripEventModel{
		TransactionRef:  txnID,
		PaymentProvider: provider,
		PaymentStatus:   status,
		Amount:          decimal.New(transaction.Amount, -2),
		DriverTip:       decimal.New(tip, -2),
		TransactionType: transaction.Type,
		TransactionFee:  decimal.New(fee, -2),
	})
}

func (h *PaymentEventsHandler) HandleCashPayment(ctx context.Context, p messaging.AmqpDeliveryPayload) error {
	var payload messaging.CashPaymentPayload
	if err := messaging.DecodePayload(p, &payload); err != nil {
		return err
	}

	// Idempotent processing to skip trips that are already paid
	paid, err := h.repo.HasSuccessfulTransaction(ctx, payload.TripID)
	if err != nil {
		return err
	}
	if paid {
		return nil
	}

	// Sent before the transaction is created, because a retry skips paid trips. The trip
	// service ignores a repeated completion.
	if err := h.markTripAsCompleted(ctx, &messaging.TripUpdateQueuePayload{
		TripID:      payload.TripID,
		CashPayment: true,
	}); err != nil {
		return err
	}

	// Cash gets its own settled transaction. A pending card transaction for the
	// trip is left pending, so a late webhook for it is still recorded.
	txnID, err := h.repo.CreateTransaction(ctx, &repo.CreateTransactionData{
		TripID:         payload.TripID,
		Amount:         payload.Amount,
		ExpectedAmount: payload.Amount,
		Type:           types.TransactionRideFare,
		Status:         types.PaymentStatusSuccess,
	})
	if err != nil {
		return err
	}

	telemetry.RecordSettled(ctx, types.TransactionRideFare, "none", types.PaymentStatusSuccess, 1)

	// Send transaction status to rider
	if err := h.sendTransactionStatus(ctx, payload.RiderID, types.PaymentStatusSuccess); err != nil {
		log.Warn().Err(err).Msg("Failed to send transaction status to rider")
	}

	// Update analytics
	return analytics.SendEvent(ctx, h.bus, &models.TripEventModel{
		TransactionRef:  txnID,
		PaymentProvider: "none",
		PaymentStatus:   types.PaymentStatusSuccess,
		Amount:          decimal.New(payload.Amount, -2),
		TransactionType: types.TransactionRideFare,
	})
}

func (h *PaymentEventsHandler) HandleDriverPayout(ctx context.Context, p messaging.AmqpDeliveryPayload) error {
	var payoutPayload messaging.DriverPayoutPayload
	if err := messaging.DecodePayload(p, &payoutPayload); err != nil {
		return err
	}

	// Check payment gateway status
	gatewayStatusKey := "gateway:paystack:status"
	n, err := h.cache.Exists(ctx, gatewayStatusKey).Result()
	if err != nil {
		return fmt.Errorf("failed to fetch gateway status from cache")
	}

	if n > 0 {
		log.Warn().Msg("Skipping driver payout. Paystack API is currently unavailable")
		return nil
	}

	// Skip drivers with a transfer in flight. This also covers payouts created before
	// they were numbered, which CreatePayoutTransactions can't detect.
	recipients := make([]string, 0, len(payoutPayload.Drivers))
	for _, d := range payoutPayload.Drivers {
		recipients = append(recipients, d.RecipientCode)
	}
	pending, err := h.repo.GetPendingPayoutTransactions(ctx, recipients)
	if err != nil {
		return err
	}
	pendingRecipients := make(map[string]struct{}, len(pending))
	for _, txn := range pending {
		pendingRecipients[txn.DriverRecipientCode] = struct{}{}
	}

	// Create payout transactions
	var txnData []repo.CreateTransactionData
	for _, d := range payoutPayload.Drivers {
		if d.RecipientCode == "" || d.Amount <= 0 {
			log.Warn().Str("driver_id", d.DriverID).Msg("Skipping payout with no recipient or amount")
			continue
		}
		if _, ok := pendingRecipients[d.RecipientCode]; ok {
			log.Info().Str("driver_id", d.DriverID).Msg("Skipping payout with an in-flight transfer")
			continue
		}

		txnFee := h.calculateTransferFee(d.Amount)
		if d.Amount <= txnFee {
			log.Warn().Str("driver_id", d.DriverID).Int64("amount", d.Amount).Msg("Skipping payout smaller than its transfer fee")
			continue
		}

		txnData = append(txnData, repo.CreateTransactionData{
			DriverID:            d.DriverID,
			DriverRecipientCode: d.RecipientCode,
			Amount:              d.Amount - txnFee,
			Type:                types.TransactionPayout,
			TransferFee:         txnFee,
			PayoutSeq:           d.PayoutSeq,
		})
	}

	if len(txnData) == 0 {
		return nil
	}

	txnIDs, err := h.repo.CreatePayoutTransactions(ctx, txnData)
	if err != nil {
		return err
	}

	// Configure bulk transfer payload
	var transfers []*contracts.TransferDetails
	var sentIDs []string
	for i, d := range txnData {
		if txnIDs[i] == "" {
			log.Info().Str("driver_id", d.DriverID).Int64("payout_seq", d.PayoutSeq).Msg("Skipping payout that is already claimed")
			continue
		}

		sentIDs = append(sentIDs, txnIDs[i])
		transfers = append(transfers, &contracts.TransferDetails{
			Amount:    d.Amount,
			Recipient: d.DriverRecipientCode,
			Reference: txnIDs[i],
			Reason:    "WAYFARE INC. - Driver Payout",
		})
	}

	if len(transfers) == 0 {
		return nil
	}

	transferPayload, err := json.Marshal(contracts.BulkTransferPayload{
		Currency:  contracts.CurrencyNGN,
		Source:    "balance",
		Transfers: transfers,
	})
	if err != nil {
		return fmt.Errorf("failed to marshal bulk transfer payload. %s", err.Error())
	}

	// Configure request details
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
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
		// The request may or may not have reached Paystack. Leave the payout
		// transactions pending so the next cron skips them; the transfer webhook
		// or manual review has to settle them.
		log.Error().Err(err).Msg("Error sending bulk transfer request to Paystack API; leaving payouts pending for reconciliation")
		return nil
	}
	defer response.Body.Close()

	body, err := io.ReadAll(response.Body)
	if err != nil {
		log.Error().Err(err).Msg("Error reading bulk transfer response; leaving payouts pending for reconciliation")
		return nil
	}

	if response.StatusCode >= 500 {
		// Mark payment gateway as unavailable. The transactions stay pending,
		// because Paystack may still have created the transfers.
		if err := h.cache.Set(ctx, gatewayStatusKey, "unavailable", 30*time.Minute).Err(); err != nil {
			log.Error().Err(err).Msg("Error setting gateway status")
		}

		log.Error().
			Int("http_status", response.StatusCode).
			Msg("Paystack bulk transfer failed; leaving payouts pending for reconciliation")
		return nil
	}

	if response.StatusCode >= 400 {
		var gatewayErr contracts.GatewayErrorResponse
		_ = json.Unmarshal(body, &gatewayErr)
		log.Error().
			Int("http_status", response.StatusCode).
			Str("message", gatewayErr.Message).
			Msg("Paystack rejected the bulk transfer request")

		if err := h.repo.UpdateBatchTransactions(ctx, sentIDs, types.PaymentStatusFailed, types.ProviderPaystack); err != nil {
			return err
		}
		telemetry.RecordSettled(ctx, types.TransactionPayout, types.ProviderPaystack, types.PaymentStatusFailed, len(sentIDs))

		if err := h.sendPayoutAnalytics(ctx, transfers, types.PaymentStatusFailed); err != nil {
			return err
		}

		return nil
	}

	// Read per-transfer results. Successful transfers stay pending until their
	// webhook confirms them; only failures are settled here.
	var bulkResponse contracts.BulkTransferResponse
	if err := json.Unmarshal(body, &bulkResponse); err != nil {
		log.Error().Err(err).Msg("Failed to unmarshal bulk transfer response")
		return nil
	}

	failedRefs := make(map[string]struct{})
	if !bulkResponse.Status {
		log.Warn().Str("message", bulkResponse.Message).Msg("Paystack bulk transfer was not accepted")
		for _, transfer := range transfers {
			failedRefs[transfer.Reference] = struct{}{}
		}
	} else {
		for _, transfer := range bulkResponse.Data {
			switch strings.ToLower(transfer.Status) {
			case "failed", "reversed":
				failedRefs[transfer.Reference] = struct{}{}
			}
		}
	}

	if len(failedRefs) == 0 {
		return nil
	}

	var failedIDs []string
	var failedTransfers []*contracts.TransferDetails
	for _, transfer := range transfers {
		if _, ok := failedRefs[transfer.Reference]; !ok {
			continue
		}
		failedIDs = append(failedIDs, transfer.Reference)
		failedTransfers = append(failedTransfers, transfer)
	}

	if err := h.repo.UpdateBatchTransactions(ctx, failedIDs, types.PaymentStatusFailed, types.ProviderPaystack); err != nil {
		return err
	}
	telemetry.RecordSettled(ctx, types.TransactionPayout, types.ProviderPaystack, types.PaymentStatusFailed, len(failedIDs))

	return h.sendPayoutAnalytics(ctx, failedTransfers, types.PaymentStatusFailed)
}

func (h *PaymentEventsHandler) sendPayoutAnalytics(ctx context.Context, transfers []*contracts.TransferDetails, status types.PaymentStatus) error {
	for _, transfer := range transfers {
		tripEvent := &models.TripEventModel{
			TransactionRef:  transfer.Reference,
			PaymentProvider: types.ProviderPaystack,
			PaymentStatus:   status,
			Amount:          decimal.New(transfer.Amount, -2),
			TransactionType: types.TransactionPayout,
		}
		if err := analytics.SendEvent(ctx, h.bus, tripEvent); err != nil {
			return err
		}
	}

	return nil
}
