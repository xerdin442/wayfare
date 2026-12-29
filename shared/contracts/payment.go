package contracts

import (
	"bytes"
	"encoding/json"
)

// CurrencyNGN is the only currency we charge in.
const CurrencyNGN = "NGN"

type GatewayErrorResponse struct {
	Message string `json:"message,omitempty"`
	Code    string `json:"code,omitempty"`
	Type    string `json:"type,omitempty"`     // Paystack only
	ErrorID string `json:"error_id,omitempty"` // Flutterwave only
}

type PaymentMetadata struct {
	TripID       string `json:"trip_id"`
	UserID       string `json:"user_id"`
	TripRating   int64  `json:"trip_rating"`
	RiderComment string `json:"rider_comment,omitempty"`
	DriverTip    int64  `json:"driver_tip,omitempty"`
}

// PaystackMetadata reads checkout metadata whether Paystack echoes it back as an
// object or as the JSON string it was sent as. Any other shape (transfer events
// carry none) decodes to the zero value.
type PaystackMetadata struct {
	PaymentMetadata
}

func (m *PaystackMetadata) UnmarshalJSON(data []byte) error {
	var raw string
	if err := json.Unmarshal(data, &raw); err == nil {
		data = []byte(raw)
	}

	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil
	}

	return json.Unmarshal(trimmed, &m.PaymentMetadata)
}

type FlutterwaveCustomer struct {
	Email string `json:"email"`
}

type FlutterwaveCheckoutRequest struct {
	Amount      float64              `json:"amount"`
	Currency    string               `json:"currency"`
	TxRef       string               `json:"tx_ref"`
	RedirectURL string               `json:"redirect_url"` // where the customer goes after paying
	Customer    *FlutterwaveCustomer `json:"customer"`
	Meta        *PaymentMetadata     `json:"meta"`
}

type FlutterwaveCheckoutResponse struct {
	Status  string `json:"status"` // "success" or "error", unlike Paystack's bool
	Message string `json:"message"`
	Data    struct {
		Link string `json:"link"`
	} `json:"data"`
}

type PaystackCheckoutRequest struct {
	Email     string   `json:"email"`
	Amount    int64    `json:"amount"`
	Reference string   `json:"reference"`
	Channels  []string `json:"channels"`
	Metadata  string   `json:"metadata"`

	// CallbackURL overrides the callback URL set on the Paystack dashboard
	CallbackURL string `json:"callback_url"`
}

type PaystackCheckoutResponse struct {
	Status  bool   `json:"status"`
	Message string `json:"message"`
	Data    struct {
		AuthorizationUrl string `json:"authorization_url"`
		Reference        string `json:"reference"`
		AccessCode       string `json:"access_code"`
	} `json:"data"`
}

type PaystackBankResponse struct {
	Status  bool   `json:"status"`
	Message string `json:"message"`
	Data    []struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
		Slug string `json:"slug"`
		Code string `json:"code"`
	} `json:"data"`
}

type AccountDetails struct {
	AccountNumber string `json:"account_number"`
	AccountName   string `json:"account_name"`
	BankName      string `json:"bank_name"`
}

type AccountVerificationResponse struct {
	Status  bool   `json:"status"`
	Message string `json:"message"`
	Data    struct {
		AccountNumber string `json:"account_number"`
		AccountName   string `json:"account_name"`
	} `json:"data"`
}

type CreateTransferRecipientPayload struct {
	Type          string `json:"type"`
	Name          string `json:"name"`
	AccountNumber string `json:"account_number"`
	BankCode      string `json:"bank_code"`
}

type TransferRecipientResponse struct {
	Status  bool   `json:"status"`
	Message string `json:"message"`
	Data    struct {
		ID            int64  `json:"id"`
		Active        bool   `json:"active"`
		RecipientCode string `json:"recipient_code"`
	} `json:"data"`
}

type TransferDetails struct {
	Amount    int64  `json:"amount"`
	Recipient string `json:"recipient"`
	Reference string `json:"reference"`
	Reason    string `json:"reason"`
}

type BulkTransferPayload struct {
	Currency  string             `json:"currency"`
	Source    string             `json:"source"`
	Transfers []*TransferDetails `json:"transfers"`
}

type BulkTransferResponse struct {
	Status  bool   `json:"status"`
	Message string `json:"message"`
	Data    []struct {
		Reference    string `json:"reference"`
		TransferCode string `json:"transfer_code"`
		Status       string `json:"status"`
	} `json:"data"`
}

type PaystackWebhookPayload struct {
	Event string `json:"event"`
	Data  struct {
		Reference     string           `json:"reference"`
		Status        string           `json:"status"`
		Amount        int64            `json:"amount"`
		ProcessingFee int64            `json:"fees"`
		Metadata      PaystackMetadata `json:"metadata"`
		Recipient     struct {
			Email         string `json:"email"`
			RecipientCode string `json:"recipient_code"`
		} `json:"recipient"`
	} `json:"data"`
}

// FlutterwaveWebhookPayload has no checkout metadata, because Flutterwave doesn't send it.
type FlutterwaveWebhookPayload struct {
	Event string `json:"event"`
	Data  struct {
		ID            int64   `json:"id"`
		Status        string  `json:"status"`
		Amount        float64 `json:"amount"`
		TxRef         string  `json:"tx_ref"`
		ProcessingFee float64 `json:"app_fee"`
	} `json:"data"`
}

type FlutterwaveVerificationResponse struct {
	Status  string `json:"status"`
	Message string `json:"message"`
	Data    struct {
		ID       int64   `json:"id"`
		TxRef    string  `json:"tx_ref"`
		Status   string  `json:"status"`
		Amount   float64 `json:"amount"`
		Currency string  `json:"currency"`
	} `json:"data"`
}
