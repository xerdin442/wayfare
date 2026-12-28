//go:build integration

// Package mongotest gives tests a real MongoDB database. Run them with "make integration",
// which starts the server.
package mongotest

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Database returns an empty database that is dropped when the test ends.
func Database(t *testing.T) *mongo.Database {
	t.Helper()

	uri := os.Getenv("TEST_MONGO_URI")
	if uri == "" {
		t.Fatal(`TEST_MONGO_URI is not set, run "make integration"`)
	}

	client, err := mongo.Connect(options.Client().ApplyURI(uri).SetServerSelectionTimeout(30 * time.Second))
	if err != nil {
		t.Fatalf("failed to connect to MongoDB: %v", err)
	}
	db := client.Database("test_" + bson.NewObjectID().Hex())

	t.Cleanup(func() {
		ctx := context.Background()
		if err := db.Drop(ctx); err != nil {
			t.Errorf("failed to drop test database: %v", err)
		}
		_ = client.Disconnect(ctx)
	})
	return db
}

// Insert adds documents to a collection, which checks them against its validator.
func Insert(t *testing.T, coll *mongo.Collection, documents ...any) {
	t.Helper()
	if _, err := coll.InsertMany(context.Background(), documents); err != nil {
		t.Fatalf("failed to insert into %s: %v", coll.Name(), err)
	}
}

// Concurrently runs n calls at the same time and returns their errors.
func Concurrently(n int, call func(i int) error) []error {
	errs := make([]error, n)
	start := make(chan struct{})

	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			<-start
			errs[i] = call(i)
		})
	}
	close(start)
	wg.Wait()
	return errs
}
