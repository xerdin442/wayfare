package service

import (
	"context"
	"errors"

	"github.com/xerdin442/wayfare/shared/models"
	pb "github.com/xerdin442/wayfare/shared/pkg"
	"github.com/xerdin442/wayfare/shared/util"
	"golang.org/x/crypto/bcrypt"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const errInvalidCredentials = "invalid email or password"

type riderRepository interface {
	GetRiderByID(ctx context.Context, riderId string) (*models.RiderModel, error)
	GetRiderByEmail(ctx context.Context, email string) (*models.RiderModel, error)
	CreateRiderAccount(ctx context.Context, details *pb.SignupRiderRequest) (*models.RiderModel, error)
}

type RiderService struct {
	pb.UnimplementedRiderServiceServer
	repo riderRepository
}

func NewRiderService(r riderRepository) *RiderService {
	return &RiderService{
		repo: r,
	}
}

func (s *RiderService) GetRiderProfile(ctx context.Context, req *pb.GetProfileRequest) (*pb.RiderProfileResponse, error) {
	rider, err := s.repo.GetRiderByID(ctx, req.UserId)
	if err != nil {
		if err == util.ErrDocumentNotFound {
			return nil, status.Error(codes.NotFound, err.Error())
		}
		return nil, status.Error(codes.Internal, "internal server error")
	}

	return &pb.RiderProfileResponse{
		Rider: &pb.Rider{
			Id:             rider.ID.Hex(),
			Name:           rider.Name,
			Email:          rider.Email,
			Phone:          rider.Phone,
			ProfilePicture: rider.ProfilePicture,
		},
	}, nil
}

func (s *RiderService) Login(ctx context.Context, req *pb.LoginRequest) (*pb.AuthResponse, error) {
	existingRider, err := s.repo.GetRiderByEmail(ctx, req.Email)
	if err != nil {
		return nil, status.Error(codes.Internal, "internal server error")
	}

	// An unknown email and a wrong password get the same error, and take the same
	// bcrypt time, so a login attempt doesn't reveal which emails are registered
	if existingRider == nil {
		util.CompareDummyPassword(req.Password)
		return nil, status.Error(codes.Unauthenticated, errInvalidCredentials)
	}

	if err := bcrypt.CompareHashAndPassword([]byte(existingRider.Password), []byte(req.Password)); err != nil {
		return nil, status.Error(codes.Unauthenticated, errInvalidCredentials)
	}

	return &pb.AuthResponse{
		UserId: existingRider.ID.Hex(),
	}, nil
}

func (s *RiderService) Signup(ctx context.Context, req *pb.SignupRiderRequest) (*pb.AuthResponse, error) {
	existingRider, err := s.repo.GetRiderByEmail(ctx, req.Email)
	if err != nil {
		return nil, status.Error(codes.Internal, "internal server error")
	}

	if existingRider != nil {
		return nil, status.Error(codes.AlreadyExists, "rider already exists with this email")
	}

	rider, err := s.repo.CreateRiderAccount(ctx, req)
	if err != nil {
		if errors.Is(err, util.ErrEmailTaken) {
			return nil, status.Error(codes.AlreadyExists, "rider already exists with this email")
		}
		return nil, status.Error(codes.Internal, "internal server error")
	}

	return &pb.AuthResponse{
		UserId: rider.ID.Hex(),
	}, nil
}
