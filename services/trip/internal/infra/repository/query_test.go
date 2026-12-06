package repo

import (
	"math"
	"testing"

	"github.com/paulmach/orb"
	"github.com/xerdin442/wayfare/shared/types"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestActiveTripRequestsFilterUsesGeoJSONPickupAndNonZeroRadius(t *testing.T) {
	filter := activeTripRequestsFilter(orb.Point{3.4, 6.5})

	if _, ok := filter["route.pickup"]; !ok {
		t.Fatal("expected the indexed route.pickup GeoJSON field")
	}
	if _, ok := filter["route.pickup.coordinates"]; ok {
		t.Fatal("coordinates subfield is not the indexed field")
	}

	geoWithin, ok := filter["route.pickup"].(bson.M)["$geoWithin"].(bson.M)
	if !ok {
		t.Fatal("expected a $geoWithin clause")
	}

	centerSphere, ok := geoWithin["$centerSphere"].([]any)
	if !ok || len(centerSphere) != 2 {
		t.Fatalf("unexpected $centerSphere clause: %#v", geoWithin["$centerSphere"])
	}

	radius, ok := centerSphere[1].(float64)
	if !ok {
		t.Fatalf("expected a float radius, got %T", centerSphere[1])
	}

	want := 5000.0 / 6378137.0
	if math.Abs(radius-want) > 1e-12 {
		t.Fatalf("unexpected radius %v, want %v", radius, want)
	}
	if radius == 0 {
		t.Fatal("radius must not be zero")
	}

	statuses, ok := filter["status"].(bson.M)["$in"].([]types.TripStatus)
	if !ok {
		t.Fatalf("unexpected status clause: %#v", filter["status"])
	}
	for _, status := range statuses {
		if status == "searching" {
			t.Fatal("searching trips are requests, not ongoing demand")
		}
	}
}
