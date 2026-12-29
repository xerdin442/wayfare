package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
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
	pb "github.com/xerdin442/wayfare/shared/pkg"
	"github.com/xerdin442/wayfare/shared/tracing"
	"github.com/xerdin442/wayfare/shared/types"
	"github.com/xerdin442/wayfare/shared/util"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type paymentRepository interface {
	GetTripByID(ctx context.Context, tripId string) (*models.TripModel, error)
	GetDriverByID(ctx context.Context, driverId string) (*models.DriverModel, error)
	GetTransactionByFilterID(ctx context.Context, id string) (*models.TransactionModel, error)
	CreateTransaction(ctx context.Context, data *repo.CreateTransactionData) (string, error)
	UpdateTransaction(ctx context.Context, txnId string, status types.PaymentStatus, provider types.PaymentProvider) error
	SetCheckoutSession(ctx context.Context, txnId string, provider types.PaymentProvider, checkoutURL string) error
}

// checkoutSessionReuseWindow is how long a retry can reuse an unpaid checkout session.
const checkoutSessionReuseWindow = 30 * time.Minute

// paymentRedirectPath is where both providers send customers after a checkout. Flutterwave adds
// the outcome to the URL, also when they cancel; Paystack only adds the transaction reference.
// A placeholder until the frontend's routes are confirmed.
const paymentRedirectPath = "/pay"

type paymentCache interface {
	Exists(ctx context.Context, keys ...string) *redis.IntCmd
	Set(ctx context.Context, key string, value interface{}, expiration time.Duration) *redis.StatusCmd
}

type PaymentService struct {
	pb.UnimplementedPaymentServiceServer
	repo       paymentRepository
	cache      paymentCache
	bus        messaging.MessageBus
	env        *secrets.Secrets
	httpClient *http.Client
}

func NewPaymentService(r paymentRepository, b messaging.MessageBus, c paymentCache, s *secrets.Secrets) *PaymentService {
	return &PaymentService{
		repo:       r,
		cache:      c,
		bus:        b,
		env:        s,
		httpClient: tracing.NewHttpClient(),
	}
}

func (s *PaymentService) sendApiRequest(ctx context.Context, url, secretKey string, payload io.Reader) ([]byte, error) {
	// Configure request details
	req, err := http.NewRequestWithContext(ctx, "POST", url, payload)
	if err != nil {
		log.Error().Err(err).Msg("Failed to build HTTP request")
		return nil, err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+secretKey)

	// Send request to payment provider
	response, err := s.httpClient.Do(req)
	if err != nil {
		log.Error().Err(err).Msg("Failed to send request to payment provider")
		return nil, util.ErrApiRequestFailure
	}
	defer response.Body.Close()

	if response.StatusCode >= 400 {
		// A 5xx is transient and can be retried or failed over; a 4xx is a permanent rejection.
		sentinel := util.ErrProviderRejected
		if response.StatusCode >= 500 {
			sentinel = util.ErrGatewayUnavailable
		}

		var gatewayErr contracts.GatewayErrorResponse
		if errorBody, err := io.ReadAll(response.Body); err == nil {
			_ = json.Unmarshal(errorBody, &gatewayErr)
		}

		// Log error details for debugging
		log.Error().
			Int("http_status", response.StatusCode).
			Str("provider_url", url).
			Str("message", gatewayErr.Message).
			Str("code", gatewayErr.Code).
			Str("type", gatewayErr.Type).
			Str("error_id", gatewayErr.ErrorID).
			Msg("Gateway error response")

		return nil, sentinel
	}

	body, err := io.ReadAll(response.Body)
	if err != nil {
		log.Error().Err(err).Msg("Failed to read API response body")
		return nil, err
	}

	return body, nil
}

func (s *PaymentService) isGatewayUnavailable(err error) bool {
	return err == util.ErrGatewayUnavailable || err == util.ErrApiRequestFailure
}

func (s *PaymentService) generatePaystackCheckout(ctx context.Context, req *contracts.PaystackCheckoutRequest) (string, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		log.Error().Err(err).Msg("Failed to marshal paystack checkout request payload")
		return "", err
	}

	httpResp, err := s.sendApiRequest(
		ctx,
		fmt.Sprintf("%s/transaction/initialize", s.env.PaystackApiUrl),
		s.env.PaystackSecretKey,
		bytes.NewBuffer(payload),
	)
	if err != nil {
		return "", err
	}

	var checkoutInfo contracts.PaystackCheckoutResponse
	if err := json.Unmarshal(httpResp, &checkoutInfo); err != nil {
		log.Error().Err(err).Msg("Failed to unmarshal paystack checkout response")
		return "", err
	}

	if !checkoutInfo.Status || checkoutInfo.Data.AuthorizationUrl == "" {
		log.Error().
			Str("message", checkoutInfo.Message).
			Msg("Paystack did not return a checkout url")
		return "", util.ErrProviderRejected
	}

	return checkoutInfo.Data.AuthorizationUrl, nil
}

func (s *PaymentService) generateFlutterwaveCheckout(ctx context.Context, req *contracts.FlutterwaveCheckoutRequest) (string, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		log.Error().Err(err).Msg("Failed to marshal flutterwave checkout request payload")
		return "", err
	}

	httpResp, err := s.sendApiRequest(
		ctx,
		fmt.Sprintf("%s/payments", s.env.FlutterwaveApiUrl),
		s.env.FlutterwaveSecretKey,
		bytes.NewBuffer(payload),
	)
	if err != nil {
		return "", err
	}

	var checkoutInfo contracts.FlutterwaveCheckoutResponse
	if err := json.Unmarshal(httpResp, &checkoutInfo); err != nil {
		log.Error().Err(err).Msg("Failed to unmarshal flutterwave checkout response")
		return "", err
	}

	if checkoutInfo.Status != "success" || checkoutInfo.Data.Link == "" {
		log.Error().
			Str("message", checkoutInfo.Message).
			Msg("Flutterwave did not return a checkout link")
		return "", util.ErrProviderRejected
	}

	return checkoutInfo.Data.Link, nil
}

// paymentRedirectURL is the frontend page that customers return to after a checkout.
// FRONTEND_URL is only a domain, because the gateway also uses it for cookies.
func (s *PaymentService) paymentRedirectURL() string {
	scheme := "https"
	if s.env.Environment == "development" {
		scheme = "http"
	}
	return fmt.Sprintf("%s://%s%s", scheme, s.env.FrontendUrl, paymentRedirectPath)
}

func (s *PaymentService) buildCheckoutPayloads(req *pb.InitiateCheckoutRequest, txnID string, amount, tipAmount int64) (
	*contracts.PaystackCheckoutRequest,
	*contracts.FlutterwaveCheckoutRequest,
	error,
) {
	metadata := &contracts.PaymentMetadata{
		TripID:       req.TripId,
		UserID:       req.UserId,
		TripRating:   req.TripRating,
		RiderComment: req.RiderComment,
		DriverTip:    tipAmount,
	}

	paystackMetadata, err := json.Marshal(metadata)
	if err != nil {
		log.Error().Err(err).Msg("failed to marshal payment metadata for checkout request")
		return nil, nil, err
	}

	paystackPayload := &contracts.PaystackCheckoutRequest{
		Email:     req.Email,
		Amount:    amount + tipAmount, // kobo amount
		Reference: txnID,
		Channels:  []string{"bank_transfer"},
		Metadata:  string(paystackMetadata),

		CallbackURL: s.paymentRedirectURL(),
	}

	flutterwavePayload := &contracts.FlutterwaveCheckoutRequest{
		Amount:      float64(amount+tipAmount) / 100, // naira amount, keeping kobo as decimals
		Currency:    contracts.CurrencyNGN,
		TxRef:       txnID,
		RedirectURL: s.paymentRedirectURL(),
		Meta:        metadata,
		Customer: &contracts.FlutterwaveCustomer{
			Email: req.Email,
		},
	}

	return paystackPayload, flutterwavePayload, nil
}

func (s *PaymentService) resolvePaymentProvider(ctx context.Context, cacheKey string) types.PaymentProvider {
	n, err := s.cache.Exists(ctx, cacheKey).Result()
	if err != nil {
		log.Error().Err(err).Msg("Error fetching gateway status")
		return types.ProviderPaystack
	}

	if n > 0 {
		return types.ProviderFlutterwave
	}

	return types.ProviderPaystack
}

// generateCheckoutUrl retries a provider while it is unavailable. Any other error,
// including a rejection, is returned immediately.
func (s *PaymentService) generateCheckoutUrl(
	ctx context.Context,
	provider types.PaymentProvider,
	paystackPayload *contracts.PaystackCheckoutRequest,
	flutterwavePayload *contracts.FlutterwaveCheckoutRequest,
) (string, error) {
	const maxAttempts = 3

	for attempt := 1; ; attempt++ {
		var url string
		var err error
		switch provider {
		case types.ProviderPaystack:
			url, err = s.generatePaystackCheckout(ctx, paystackPayload)
		case types.ProviderFlutterwave:
			url, err = s.generateFlutterwaveCheckout(ctx, flutterwavePayload)
		}

		if err == nil || !s.isGatewayUnavailable(err) || attempt == maxAttempts {
			return url, err
		}

		log.Warn().Int("attempt", attempt).Msgf("%v gateway is currently unavailable. retrying...", provider)

		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Duration(attempt) * 500 * time.Millisecond):
		}
	}
}

// abortCheckout settles a transaction that no provider could open a session for.
func (s *PaymentService) abortCheckout(ctx context.Context, txnID string, data *repo.CreateTransactionData) {
	log.Warn().Str("txn_id", txnID).Msg("All payment gateways are currently unavailable!")

	if err := s.repo.UpdateTransaction(ctx, txnID, types.PaymentStatusAborted, types.ProviderFlutterwave); err != nil {
		log.Error().Err(err).Str("txn_id", txnID).Msg("Failed to abort transaction")
	} else {
		telemetry.RecordSettled(ctx, data.Type, types.ProviderFlutterwave, types.PaymentStatusAborted, 1)
	}

	tripEvent := &models.TripEventModel{
		TransactionRef:  txnID,
		PaymentProvider: types.ProviderFlutterwave,
		PaymentStatus:   types.PaymentStatusAborted,
		Amount:          decimal.New(data.ExpectedAmount, -2),
		TransactionType: data.Type,
	}
	if err := analytics.SendEvent(ctx, s.bus, tripEvent); err != nil {
		log.Error().Err(err).Str("txn_id", txnID).Msg("Failed to record aborted checkout")
	}
}

func (s *PaymentService) InitiateCheckout(ctx context.Context, req *pb.InitiateCheckoutRequest) (*pb.InitiateCheckoutResponse, error) {
	const gatewayStatusKey = "gateway:paystack:status"

	var txnData repo.CreateTransactionData
	var filterID string
	var tipAmount int64

	if req.TxnType == string(types.TransactionRideFare) {
		// Tips are sent in naira and stored as kobo, so the webhook can verify the full charged amount.
		tipAmount = req.DriverTip * 100
		if tipAmount < 0 {
			return nil, status.Error(codes.InvalidArgument, "invalid tip amount")
		}

		trip, err := s.repo.GetTripByID(ctx, req.TripId)
		if err != nil {
			if err == util.ErrDocumentNotFound {
				return nil, status.Error(codes.NotFound, "invalid trip id")
			}
			return nil, status.Error(codes.Internal, "internal server error")
		}

		if trip.UserID.Hex() != req.UserId {
			return nil, status.Error(codes.NotFound, "invalid trip id")
		}
		if trip.Status != types.TripStatusAwaitingPayment {
			return nil, status.Error(codes.FailedPrecondition, "this trip is not awaiting payment")
		}

		filterID = trip.ID.Hex()
		txnData = repo.CreateTransactionData{
			TripID:         filterID,
			UserID:         req.UserId,
			TripRating:     int32(req.TripRating),
			RiderComment:   req.RiderComment,
			Amount:         trip.RideFare,
			ExpectedAmount: trip.RideFare + tipAmount,
			Type:           types.TransactionRideFare,
		}
	} else {
		driver, err := s.repo.GetDriverByID(ctx, req.UserId)
		if err != nil {
			if err == util.ErrDocumentNotFound {
				return nil, status.Error(codes.NotFound, "driver account not found")
			}
			return nil, status.Error(codes.Internal, "internal server error")
		}

		if driver.OutstandingReturns <= 0 {
			return nil, status.Error(codes.FailedPrecondition, "you have no outstanding returns to pay")
		}

		filterID = driver.ID.Hex()
		txnData = repo.CreateTransactionData{
			DriverID:       filterID,
			Amount:         driver.OutstandingReturns,
			ExpectedAmount: driver.OutstandingReturns,
			Type:           types.TransactionReturns,
		}
	}

	// Providers reject a reused reference, so a retry can only reuse a recent session
	// opened for the same amount. Otherwise it gets a new transaction, and the earlier
	// one stays pending in case its session is still paid.
	existingTxn, err := s.repo.GetTransactionByFilterID(ctx, filterID)
	if err != nil {
		return nil, status.Error(codes.Internal, "internal server error")
	}
	if existingTxn != nil &&
		existingTxn.CheckoutURL != "" &&
		existingTxn.ExpectedAmount == txnData.ExpectedAmount &&
		time.Since(existingTxn.UpdatedAt) < checkoutSessionReuseWindow {
		return &pb.InitiateCheckoutResponse{CheckoutUrl: existingTxn.CheckoutURL}, nil
	}

	txnID, err := s.repo.CreateTransaction(ctx, &txnData)
	if err != nil {
		return nil, status.Error(codes.Internal, "internal server error")
	}

	paystackPayload, flutterwavePayload, err := s.buildCheckoutPayloads(req, txnID, txnData.Amount, tipAmount)
	if err != nil {
		return nil, status.Error(codes.Internal, "internal server error")
	}

	provider := s.resolvePaymentProvider(ctx, gatewayStatusKey)
	checkoutUrl, err := s.generateCheckoutUrl(ctx, provider, paystackPayload, flutterwavePayload)

	if err != nil && s.isGatewayUnavailable(err) && provider == types.ProviderPaystack {
		// Mark primary payment gateway as unavailable and fall back to Flutterwave
		if err := s.cache.Set(ctx, gatewayStatusKey, "unavailable", 30*time.Minute).Err(); err != nil {
			log.Error().Err(err).Msg("Error setting gateway status")
		}

		provider = types.ProviderFlutterwave
		checkoutUrl, err = s.generateCheckoutUrl(ctx, provider, nil, flutterwavePayload)
	}

	if err != nil {
		switch {
		case errors.Is(err, util.ErrProviderRejected):
			// A rejected request is permanent; retrying or falling back won't fix it.
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		case s.isGatewayUnavailable(err):
			s.abortCheckout(ctx, txnID, &txnData)
			return nil, status.Error(codes.Unavailable, util.ErrGatewayUnavailable.Error())
		default:
			return nil, status.Error(codes.Internal, "internal server error")
		}
	}

	if err := s.repo.SetCheckoutSession(ctx, txnID, provider, checkoutUrl); err != nil {
		// The checkout still works; a retry just opens a new session instead of reusing this one.
		log.Warn().Err(err).Str("txn_id", txnID).Msg("Failed to store checkout session")
	}

	return &pb.InitiateCheckoutResponse{CheckoutUrl: checkoutUrl}, nil
}
