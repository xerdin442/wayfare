package util

import "errors"

var (
	ErrMissingRoleHeader       = errors.New("missing or invalid x-user-role header")
	ErrDocumentNotFound        = errors.New("no document found")
	ErrTripSessionExpired      = errors.New("trip session has expired. please select another route on the map")
	ErrUnsupportedLocation     = errors.New("wayfare is not yet available in this location")
	ErrGatewayUnavailable      = errors.New("payment gateway is currently unavailable")
	ErrApiRequestFailure       = errors.New("failed to send api request")
	ErrUnsupportedBank         = errors.New("wayfare does not support payouts to this bank")
	ErrAccountNameMismatch     = errors.New("account name does not match the name registered with your bank. please check the spelling or order of your account name")
	ErrUnsupportedFileType     = errors.New("unsupported file type")
	ErrFileTooLarge            = errors.New("file exceeds the maximum upload size of 5MB")
	ErrAccountNotVerified      = errors.New("failed to verify your bank account details. please check the account number and bank name")
	ErrTripRatingRequired      = errors.New("please rate your previous trip. this helps us maintain the quality of our service")
	ErrTripInProgress          = errors.New("you already have a trip in progress")
	ErrInvalidTripTransition   = errors.New("invalid trip status transition")
	ErrInvalidCoordinates      = errors.New("invalid trip coordinates")
	ErrInvalidWebhookSignature = errors.New("invalid webhook signature")
	ErrInvalidWebhookEvent     = errors.New("invalid webhook event")
	ErrEmptyWebhookPayload     = errors.New("empty webhook payload")
	ErrClientClosed            = errors.New("websocket client is closed")
	ErrSlowClient              = errors.New("websocket client is not keeping up with messages")
)
