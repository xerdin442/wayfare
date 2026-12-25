package messaging

import (
	"encoding/json"
	"fmt"

	"github.com/xerdin442/wayfare/shared/retry"
)

// Permanent marks a handler error that retrying cannot fix, such as a malformed or
// unroutable message. The consumer dead-letters it without further attempts.
func Permanent(err error) error {
	return retry.Permanent(err)
}

// DecodePayload unwraps the AmqpMessage envelope and decodes its data into out.
// Decoding failures are permanent, so a malformed message goes straight to the DLQ.
func DecodePayload(p AmqpDeliveryPayload, out any) error {
	var msg AmqpMessage
	if err := json.Unmarshal(p.Body, &msg); err != nil {
		return Permanent(fmt.Errorf("failed to unmarshal message from %s event: %w", p.RoutingKey, err))
	}

	if err := json.Unmarshal(msg.Data, out); err != nil {
		return Permanent(fmt.Errorf("failed to unmarshal payload from %s event: %w", p.RoutingKey, err))
	}

	return nil
}
