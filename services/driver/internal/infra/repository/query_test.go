package repo

import (
	"bytes"
	"reflect"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// resetBalancesPipeline must write values that match the "long" schema fields,
// so none of its numeric literals may be an int32 zero.
func TestResetBalancesPipelineUsesLongZeros(t *testing.T) {
	pipeline := resetBalancesPipeline(time.Unix(0, 0))

	if hasInt32Zero(pipeline) {
		t.Fatal("reset balances pipeline writes an int32 value; schema expects long")
	}
}

func TestResetBalancesPipelineNetsReturnsAgainstBalance(t *testing.T) {
	pipeline := resetBalancesPipeline(time.Unix(0, 0))

	raw, err := bson.Marshal(bson.D{{Key: "stages", Value: pipeline}})
	if err != nil {
		t.Fatalf("failed to marshal pipeline: %v", err)
	}

	if !bytes.Contains(raw, []byte("_net_balance")) {
		t.Fatal("expected the pipeline to compute a net balance")
	}
	if !bytes.Contains(raw, []byte("$subtract")) {
		t.Fatal("expected returns to be subtracted from the balance")
	}
}

func hasInt32Zero(v any) bool {
	switch x := v.(type) {
	case bson.D:
		for _, element := range x {
			if hasInt32Zero(element.Value) {
				return true
			}
		}
		return false
	case bson.A:
		for _, element := range x {
			if hasInt32Zero(element) {
				return true
			}
		}
		return false
	case mongo.Pipeline:
		for _, stage := range x {
			if hasInt32Zero(stage) {
				return true
			}
		}
		return false
	case []bson.D:
		for _, stage := range x {
			if hasInt32Zero(stage) {
				return true
			}
		}
		return false
	}

	value := reflect.ValueOf(v)
	return value.Kind() == reflect.Int32 && value.Int() == 0
}
