//go:build integration

package repo

import (
	"context"
	"errors"
	"testing"

	"github.com/xerdin442/wayfare/shared/mongotest"
	pb "github.com/xerdin442/wayfare/shared/pkg"
	"github.com/xerdin442/wayfare/shared/util"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestCreateRiderAccountRoundTrip(t *testing.T) {
	ctx, r := context.Background(), NewRiderRepository(mongotest.Database(t))

	created, err := r.CreateRiderAccount(ctx, &pb.SignupRiderRequest{
		Name: "Rider", Email: "rider@example.com", Phone: "08000000000", Password: "a-password",
	})
	if err != nil {
		t.Fatalf("failed to create rider: %v", err)
	}

	byID, err := r.GetRiderByID(ctx, created.ID.Hex())
	if err != nil {
		t.Fatalf("failed to get rider by ID: %v", err)
	}
	byEmail, err := r.GetRiderByEmail(ctx, "rider@example.com")
	if err != nil {
		t.Fatalf("failed to get rider by email: %v", err)
	}
	if byID.Name != "Rider" || byEmail == nil || byEmail.ID != created.ID {
		t.Fatalf("stored rider differs: %+v and %+v", byID, byEmail)
	}
}

func TestGetMissingRider(t *testing.T) {
	ctx, r := context.Background(), NewRiderRepository(mongotest.Database(t))

	if _, err := r.GetRiderByID(ctx, bson.NewObjectID().Hex()); !errors.Is(err, util.ErrDocumentNotFound) {
		t.Fatalf("expected ErrDocumentNotFound, got %v", err)
	}
	if rider, err := r.GetRiderByEmail(ctx, "nobody@example.com"); rider != nil || err != nil {
		t.Fatalf("expected no rider and no error, got %+v and %v", rider, err)
	}
}

func TestConcurrentSignupsWithOneEmailCreateOneRider(t *testing.T) {
	r := NewRiderRepository(mongotest.Database(t))

	created := 0
	for _, err := range mongotest.Concurrently(5, func(int) error {
		_, err := r.CreateRiderAccount(context.Background(), &pb.SignupRiderRequest{Email: "rider@example.com", Password: "a-password"})
		return err
	}) {
		switch {
		case err == nil:
			created++
		case !errors.Is(err, util.ErrEmailTaken):
			t.Errorf("expected ErrEmailTaken, got %v", err)
		}
	}
	if created != 1 {
		t.Fatalf("%d riders were created", created)
	}
}
