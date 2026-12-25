package repo

import (
	"errors"
	"reflect"
	"testing"

	"go.mongodb.org/mongo-driver/v2/mongo"
)

func TestDuplicateInsertIndexes(t *testing.T) {
	duplicate := func(i int) mongo.BulkWriteError {
		return mongo.BulkWriteError{WriteError: mongo.WriteError{Index: i, Code: 11000}}
	}
	invalid := mongo.BulkWriteError{WriteError: mongo.WriteError{Index: 1, Code: 121}}

	got, ok := duplicateInsertIndexes(mongo.BulkWriteException{WriteErrors: []mongo.BulkWriteError{duplicate(0), duplicate(2)}})
	if !ok || !reflect.DeepEqual(got, []int{0, 2}) {
		t.Fatalf("expected positions 0 and 2, got %v (%v)", got, ok)
	}

	if _, ok := duplicateInsertIndexes(mongo.BulkWriteException{WriteErrors: []mongo.BulkWriteError{duplicate(0), invalid}}); ok {
		t.Fatal("expected a validation failure to be treated as an error")
	}
	if _, ok := duplicateInsertIndexes(errors.New("connection reset")); ok {
		t.Fatal("expected a connection failure to be treated as an error")
	}
}
