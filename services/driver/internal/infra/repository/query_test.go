package repo

import (
	"bytes"
	"reflect"
	"testing"
	"time"

	"github.com/xerdin442/wayfare/shared/types"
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

func TestPayoutConfirmationUpdate(t *testing.T) {
	driverID := bson.NewObjectID()
	zero, seven := int64(0), int64(7)

	tests := []struct {
		name   string
		c      PayoutConfirmation
		filter bson.M
	}{
		{
			name:   "numbered payout matches its driver and number",
			c:      PayoutConfirmation{DriverID: driverID.Hex(), RecipientCode: "RCP", Amount: 500, PayoutSeq: &seven},
			filter: bson.M{"_id": driverID, "payout_seq": seven},
		},
		{
			name:   "first payout matches drivers without a number",
			c:      PayoutConfirmation{DriverID: driverID.Hex(), Amount: 500, PayoutSeq: &zero},
			filter: bson.M{"_id": driverID, "payout_seq": bson.M{"$in": bson.A{int64(0), nil}}},
		},
		{
			name:   "older payout falls back to the recipient code",
			c:      PayoutConfirmation{RecipientCode: "RCP", Amount: 500},
			filter: bson.M{"transfer_recipient_code": "RCP"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			filter, update, err := payoutConfirmationUpdate(&tt.c, time.Unix(0, 0))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(filter, tt.filter) {
				t.Fatalf("expected filter %v, got %v", tt.filter, filter)
			}

			inc := bson.M{"pending_payout": int64(-500), "payout_seq": int64(1)}
			if !reflect.DeepEqual(update["$inc"], inc) {
				t.Fatalf("expected %v, got %v", inc, update["$inc"])
			}
		})
	}
}

func TestPayoutReversalUpdateAppliesOncePerReference(t *testing.T) {
	driverID := bson.NewObjectID()
	filter, update, err := payoutReversalUpdate(&PayoutReversal{DriverID: driverID.Hex(), Amount: 500, Reference: "txn"}, time.Unix(0, 0))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if want := (bson.M{"_id": driverID, "reversed_payouts": bson.M{"$ne": "txn"}}); !reflect.DeepEqual(filter, want) {
		t.Fatalf("expected filter %v, got %v", want, filter)
	}
	if want := (bson.M{"pending_payout": int64(500)}); !reflect.DeepEqual(update["$inc"], want) {
		t.Fatalf("expected %v, got %v", want, update["$inc"])
	}
	if want := (bson.M{"reversed_payouts": "txn"}); !reflect.DeepEqual(update["$push"], want) {
		t.Fatalf("expected %v, got %v", want, update["$push"])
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

func TestDriverDetailsUpdateCreditsEachTripOnce(t *testing.T) {
	driverID, tripID := bson.NewObjectID(), bson.NewObjectID()

	filter, update, err := driverDetailsUpdate(driverID.Hex(), &DriverUpdateData{
		TripID: tripID.Hex(), TripCountUpdate: true, BalanceDelta: 370_000, Status: types.DriverStatusOnline,
	}, time.Now())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if want := (bson.M{"_id": driverID, "credited_trips": bson.M{"$ne": tripID}}); !reflect.DeepEqual(filter, want) {
		t.Fatalf("filter = %v, want %v", filter, want)
	}
	if want := (bson.M{"available_balance": int64(370_000), "total_completed_trips": int32(1)}); !reflect.DeepEqual(update["$inc"], want) {
		t.Fatalf("$inc = %v, want %v", update["$inc"], want)
	}
	if want := (bson.M{"credited_trips": bson.M{"$each": bson.A{tripID}, "$slice": -maxCreditedTrips}}); !reflect.DeepEqual(update["$push"], want) {
		t.Fatalf("$push = %v, want %v", update["$push"], want)
	}
}

func TestDriverDetailsUpdateWithoutTripIsUnconditional(t *testing.T) {
	driverID := bson.NewObjectID()

	filter, update, err := driverDetailsUpdate(driverID.Hex(), &DriverUpdateData{Status: types.DriverStatusBusy}, time.Now())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if want := (bson.M{"_id": driverID}); !reflect.DeepEqual(filter, want) {
		t.Fatalf("filter = %v, want %v", filter, want)
	}
	if len(update) != 1 || update["$set"].(bson.M)["status"] != types.DriverStatusBusy {
		t.Fatalf("unexpected update: %v", update)
	}
}
