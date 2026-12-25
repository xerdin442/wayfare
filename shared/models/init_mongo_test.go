package models

import (
	"errors"
	"testing"

	"go.mongodb.org/mongo-driver/v2/mongo"
)

func duplicateKeyError(index string) error {
	return mongo.WriteException{WriteErrors: []mongo.WriteError{{
		Code:    11000,
		Message: "E11000 duplicate key error collection: wayfare.riders index: " + index + " dup key: { email: \"a@b.com\" }",
	}}}
}

func TestIsDuplicateEmail(t *testing.T) {
	if !IsDuplicateEmail(duplicateKeyError(uniqueEmailIndexName)) {
		t.Fatal("expected a duplicate on the unique email index to be detected")
	}
	if IsDuplicateEmail(duplicateKeyError("_id_")) {
		t.Fatal("expected a duplicate on another index not to count as a duplicate email")
	}
	if IsDuplicateEmail(errors.New("unique_email")) {
		t.Fatal("expected a non-duplicate-key error not to count")
	}
}
