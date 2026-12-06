package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
	_ "time/tzdata" // embed the timezone database for minimal container images

	"github.com/paulmach/orb"
	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog/log"
	"github.com/shopspring/decimal"
	"github.com/twpayne/go-polyline"
	"github.com/xerdin442/wayfare/services/trip/internal/secrets"
	"github.com/xerdin442/wayfare/shared/analytics"
	"github.com/xerdin442/wayfare/shared/contracts"
	"github.com/xerdin442/wayfare/shared/messaging"
	"github.com/xerdin442/wayfare/shared/models"
	pb "github.com/xerdin442/wayfare/shared/pkg"
	"github.com/xerdin442/wayfare/shared/tracing"
	"github.com/xerdin442/wayfare/shared/types"
	"github.com/xerdin442/wayfare/shared/util"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type tripRepository interface {
	GetLastUnratedTrip(ctx context.Context, userId string) (*models.TripModel, error)
	GetPricingPerRegion(ctx context.Context, regionId string) ([]*models.PricingModel, error)
	GetActiveTripRequests(ctx context.Context, pickupCoords orb.Point) (int64, error)
	StoreRideFares(ctx context.Context, rideFares []*pb.RideFare, route models.RouteDetails, userId, regionId string) error
	CreateTrip(ctx context.Context, fareId, userId string) (*models.TripModel, error)
	GetTripByID(ctx context.Context, tripId string) (*models.TripModel, error)
	GetUserTripHistory(ctx context.Context, userId string) ([]*models.TripModel, error)
	GetRegionBounds(ctx context.Context, pickupCoords orb.Point) (*models.RegionModel, error)
}

type tripCache interface {
	GeoSearch(ctx context.Context, key string, query *redis.GeoSearchQuery) *redis.StringSliceCmd
}

type TripService struct {
	pb.UnimplementedTripServiceServer
	repo       tripRepository
	queue      messaging.MessageBus
	cache      tripCache
	env        *secrets.Secrets
	httpClient *http.Client
}

func NewTripService(r tripRepository, q messaging.MessageBus, c tripCache, s *secrets.Secrets) *TripService {
	return &TripService{
		repo:       r,
		queue:      q,
		cache:      c,
		env:        s,
		httpClient: tracing.NewHttpClient(),
	}
}

func (s *TripService) getTripRoute(pickup, destination *pb.Coordinate) (*contracts.OsrmApiResponse, error) {
	url := fmt.Sprintf(
		"https://router.project-osrm.org/route/v1/driving/%f,%f;%f,%f?overview=full&geometries=geojson",
		pickup.Longitude, pickup.Latitude,
		destination.Longitude, destination.Latitude,
	)

	httpResp, err := s.httpClient.Get(url)
	if err != nil {
		log.Error().Err(err).
			Float64("pickup_lng", pickup.Longitude).
			Float64("pickup_lat", pickup.Latitude).
			Float64("destination_lng", destination.Longitude).
			Float64("destination_lat", destination.Latitude).
			Msg("failed to fetch trip routes from osrm api")

		return nil, err
	}
	defer httpResp.Body.Close()

	if httpResp.StatusCode != http.StatusOK {
		log.Error().Int("status_code", httpResp.StatusCode).Msg("osrm api error")
		return nil, fmt.Errorf("error fetching routes for trip coordinates")
	}

	body, err := io.ReadAll(httpResp.Body)
	if err != nil {
		log.Error().Err(err).Msg("failed to read osrm api response body")
		return nil, err
	}

	var osrmResp contracts.OsrmApiResponse
	if err := json.Unmarshal(body, &osrmResp); err != nil {
		log.Error().Err(err).Msg("failed to unmarshal osrm api response")
		return nil, err
	}

	return &osrmResp, nil
}

func (s *TripService) checkWeatherConditions(pickupCoords orb.Point) (float64, error) {
	url := fmt.Sprintf(
		"https://api.openweathermap.org/data/2.5/weather?lat=%f&lon=%f&appid=%s",
		pickupCoords.Lat(), pickupCoords.Lon(), s.env.OpenweatherApiKey,
	)

	httpResp, err := s.httpClient.Get(url)
	if err != nil {
		log.Error().Err(err).Msg("failed to fetch weather conditions from openweather api")
		return 0, err
	}
	defer httpResp.Body.Close()

	if httpResp.StatusCode != http.StatusOK {
		log.Error().Int("status_code", httpResp.StatusCode).Msg("openweather api error")
		return 0, fmt.Errorf("error fetching weather conditions for pickup coordinates")
	}

	body, err := io.ReadAll(httpResp.Body)
	if err != nil {
		log.Error().Err(err).Msg("failed to read openweather api response body")
		return 0, err
	}

	var openweatherResp contracts.OpenweatherApiResponse
	if err := json.Unmarshal(body, &openweatherResp); err != nil {
		log.Error().Err(err).Msg("failed to unmarshal openweather api response")
		return 0, err
	}

	weatherId := 0
	if len(openweatherResp.Weather) > 0 {
		weatherId = openweatherResp.Weather[0].ID
	} else {
		log.Warn().Msg("openweather response had no weather conditions, using no weather surge")
	}
	surgeFactor := 1.0

	switch {
	case weatherId >= 200 && weatherId <= 232: // Thunderstorm
		surgeFactor = 1.8
	case weatherId >= 300 && weatherId <= 321: // Drizzle
		surgeFactor = 1.2
	case weatherId >= 500 && weatherId <= 531: // Rain
		surgeFactor = 1.5
	case weatherId >= 800:
		surgeFactor = 1.0
	}

	return surgeFactor, nil
}

func (s *TripService) checkDemandAndSupply(ctx context.Context, pickupCoords orb.Point) (float64, error) {
	nearbyDrivers, err := s.cache.GeoSearch(ctx, "drivers_locations", &redis.GeoSearchQuery{
		Longitude:  pickupCoords.Lon(),
		Latitude:   pickupCoords.Lat(),
		Radius:     5,
		RadiusUnit: "km",
		Sort:       "ASC",
	}).Result()
	if err != nil {
		return 0, err
	}

	tripRequests, err := s.repo.GetActiveTripRequests(ctx, pickupCoords)
	if err != nil {
		return 0, err
	}

	activeDrivers := len(nearbyDrivers)
	if activeDrivers == 0 {
		// With no supply near the pickup, demand is effectively unbounded.
		// Apply the maximum surge when there is actually demand.
		if tripRequests > 0 {
			return 1.8, nil
		}
		return 1.0, nil
	}

	ratio := float64(tripRequests) / float64(activeDrivers)
	switch {
	case ratio >= 5:
		return 1.8, nil
	case ratio >= 3:
		return 1.5, nil
	case ratio >= 1.5:
		return 1.2, nil
	default:
		return 1.0, nil
	}
}

func (s *TripService) estimateRideFares(ctx context.Context, regionId string, route *pb.Route, pickupCoords orb.Point) ([]*pb.RideFare, error) {
	// Get pricing categories per region
	priceConfig, err := s.repo.GetPricingPerRegion(ctx, regionId)
	if err != nil {
		return nil, err
	}

	// Get multiplier based on weather conditions
	weatherSurgeFactor, err := s.checkWeatherConditions(pickupCoords)
	if err != nil {
		return nil, err
	}

	// Get multiplier based on demand and supply
	demandSupplySurgeFactor, err := s.checkDemandAndSupply(ctx, pickupCoords)
	if err != nil {
		return nil, err
	}

	// Convert metric to standard units
	distKm := route.Distance / 1000.0
	durMin := route.Duration / 60.0

	rideFares := make([]*pb.RideFare, 0, len(priceConfig))

	location, err := time.LoadLocation("Africa/Lagos")
	if err != nil {
		log.Warn().Err(err).Msg("failed to load Africa/Lagos timezone, falling back to UTC")
		location = time.UTC
	}
	hour := time.Now().In(location).Hour()

	// Estimate ride fare per package
	for _, cfg := range priceConfig {
		distanceCost := int64(distKm * float64(cfg.PerKm))
		timeCost := int64(durMin * float64(cfg.PerMinute))
		totalCost := cfg.BaseFee + distanceCost + timeCost

		// Apply minimum fare if total cost is below fare threshold
		estimatedPrice := max(totalCost, cfg.MinFare)

		// Apply surge factors
		surgeFactor := min(2.4, weatherSurgeFactor*demandSupplySurgeFactor)
		estimatedPrice = int64(float64(estimatedPrice) * surgeFactor)

		// Check if trip is eligible for after hours fee
		if hour >= 0 && hour < 5 {
			estimatedPrice += cfg.AfterHoursFee
		}

		// Round up to nearest hundred
		const nearestNaira = 100 * 100
		rideAmount := ((estimatedPrice + nearestNaira - 1) / nearestNaira) * nearestNaira

		rideFares = append(rideFares, &pb.RideFare{
			PackageSlug: string(cfg.CarPackage),
			Amount:      rideAmount,
			Route:       route,
		})
	}

	return rideFares, nil
}

func validCoordinateRange(c *pb.Coordinate) bool {
	if c == nil {
		return false
	}
	if c.Latitude < -90 || c.Latitude > 90 {
		return false
	}
	return c.Longitude >= -180 && c.Longitude <= 180
}

func validCoordinate(c *pb.Coordinate) bool {
	if !validCoordinateRange(c) {
		return false
	}
	// (0, 0) is valid on a map but never a real pickup or destination
	return c.Latitude != 0 || c.Longitude != 0
}

func (s *TripService) GetTripDetails(ctx context.Context, req *pb.TripDetailsRequest) (*pb.TripDetailsResponse, error) {
	trip, err := s.repo.GetTripByID(ctx, req.TripId)
	if err != nil {
		if err == util.ErrDocumentNotFound {
			return nil, status.Error(codes.NotFound, err.Error())
		}
		return nil, status.Error(codes.Internal, "internal server error")
	}

	var driverId string
	if !trip.DriverID.IsZero() {
		driverId = trip.DriverID.Hex()
	}

	return &pb.TripDetailsResponse{
		RideFare: trip.RideFare,
		UserId:   trip.UserID.Hex(),
		Region:   trip.Region,
		DriverId: driverId,
		Status:   string(trip.Status),
	}, nil
}

func (s *TripService) PreviewTrip(ctx context.Context, req *pb.PreviewTripRequest) (*pb.PreviewTripResponse, error) {
	if !validCoordinate(req.Pickup) || !validCoordinate(req.Destination) {
		return nil, status.Error(codes.InvalidArgument, util.ErrInvalidCoordinates.Error())
	}

	// Check if the user rated their last trip
	lastTrip, err := s.repo.GetLastUnratedTrip(ctx, req.UserId)
	if err != nil {
		return nil, status.Error(codes.Internal, "internal server error")
	}

	if lastTrip != nil {
		var pickupAddress, destinationAddress string
		if len(lastTrip.Route.Addresses) >= 2 {
			pickupAddress = lastTrip.Route.Addresses[0]
			destinationAddress = lastTrip.Route.Addresses[1]
		}

		data, err := json.Marshal(contracts.WebsocketMessage{
			Type: string(messaging.TripEventRatingRequired),
			Data: contracts.TripRatingRequiredResponse{
				TripId: lastTrip.ID.Hex(),
				Pickup: types.Coordinate{
					Latitude:  lastTrip.Route.Pickup.Coordinates.Lat(),
					Longitude: lastTrip.Route.Pickup.Coordinates.Lon(),
					Address:   pickupAddress,
				},
				Destination: types.Coordinate{
					Latitude:  lastTrip.Route.Destination.Coordinates.Lat(),
					Longitude: lastTrip.Route.Destination.Coordinates.Lon(),
					Address:   destinationAddress,
				},
				Date: lastTrip.CreatedAt,
			},
		})
		if err != nil {
			return nil, status.Error(codes.Internal, "internal server error")
		}

		if err := s.queue.PublishMessage(
			ctx,
			messaging.GatewayExchange,
			messaging.AmqpEvent(fmt.Sprintf("user.%s", req.UserId)),
			messaging.AmqpMessage{Data: data},
		); err != nil {
			return nil, status.Error(codes.Internal, "internal server error")
		}

		return nil, status.Error(codes.FailedPrecondition, util.ErrTripRatingRequired.Error())
	}

	// Extract coordinates
	pickupCoords := orb.Point{req.Pickup.Longitude, req.Pickup.Latitude}
	destinationCoords := orb.Point{req.Destination.Longitude, req.Destination.Latitude}

	// Resolve the region bounds from the pickup point
	region, err := s.repo.GetRegionBounds(ctx, pickupCoords)
	if err != nil {
		if errors.Is(err, util.ErrUnsupportedLocation) {
			return nil, status.Error(codes.FailedPrecondition, util.ErrUnsupportedLocation.Error())
		}
		return nil, status.Error(codes.Internal, "internal server error")
	}
	regionId := region.ID.Hex()

	// Get trip route
	route, err := s.getTripRoute(req.Pickup, req.Destination)
	if err != nil {
		return nil, status.Error(codes.Internal, "internal server error")
	}
	if len(route.Routes) == 0 {
		log.Error().Msg("osrm returned no routes")
		return nil, status.Error(codes.Internal, "internal server error")
	}
	routeProto := route.ToProto()

	// Estimate ride fares
	rideFares, err := s.estimateRideFares(ctx, regionId, routeProto, pickupCoords)
	if err != nil {
		return nil, status.Error(codes.Internal, "internal server error")
	}

	polylineString := string(polyline.EncodeCoords(route.Routes[0].Geometry.Coordinates))

	// Generate route details
	routeDetails := models.RouteDetails{
		Pickup: models.GeoPoint{
			Type:        "Point",
			Coordinates: pickupCoords,
		},
		Destination: models.GeoPoint{
			Type:        "Point",
			Coordinates: destinationCoords,
		},
		Addresses: []string{req.Pickup.Address, req.Destination.Address},
		Duration:  routeProto.Duration,
		Distance:  routeProto.Distance,
		Polyline:  polylineString,
	}

	// Store generated ride fares
	if err := s.repo.StoreRideFares(ctx, rideFares, routeDetails, req.UserId, regionId); err != nil {
		return nil, status.Error(codes.Internal, "internal server error")
	}

	return &pb.PreviewTripResponse{
		RideFares: rideFares,
	}, nil
}

func (s *TripService) StartTrip(ctx context.Context, req *pb.StartTripRequest) (*pb.StartTripResponse, error) {
	// Create new trip
	trip, err := s.repo.CreateTrip(ctx, req.RideFareId, req.UserId)
	if err != nil {
		switch {
		case errors.Is(err, util.ErrTripSessionExpired):
			return nil, status.Error(codes.InvalidArgument, err.Error())
		case errors.Is(err, util.ErrTripInProgress):
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		default:
			return nil, status.Error(codes.Internal, "internal server error")
		}
	}

	// Find and assign available driver
	payload := messaging.AssignDriverQueuePayload{
		Trip: types.Trip{
			ID:     trip.ID.Hex(),
			UserID: trip.UserID.Hex(),
			Status: trip.Status,
			SelectedFare: types.RideFare{
				ID:          req.RideFareId,
				PackageSlug: trip.CarPackage,
				Amount:      trip.RideFare,
				Route: types.Route{
					Distance: trip.Route.Distance,
					Duration: trip.Route.Duration,
					Geometry: []*types.Geometry{
						{
							Coordinates: []*types.Coordinate{
								{
									Latitude:  trip.Route.Pickup.Coordinates.Lat(),
									Longitude: trip.Route.Pickup.Coordinates.Lon(),
								},
								{
									Latitude:  trip.Route.Destination.Coordinates.Lat(),
									Longitude: trip.Route.Destination.Coordinates.Lon(),
								},
							},
						},
					},
				},
			},
		},
	}

	data, err := json.Marshal(payload)
	if err != nil {
		return nil, status.Error(codes.Internal, "internal server error")
	}

	msg := messaging.AmqpMessage{Data: data}
	if err := s.queue.PublishMessage(ctx, messaging.ServicesExchange, messaging.TripEventCreated, msg); err != nil {
		return nil, status.Error(codes.Internal, "internal server error")
	}

	tripEvent := &models.TripEventModel{
		TripID:                trip.ID.Hex(),
		Region:                trip.Region,
		CarPackage:            trip.CarPackage,
		TripStatus:            trip.Status,
		PredictedDurationMins: decimal.NewFromFloat(trip.Route.Duration).Div(decimal.NewFromInt(60)),
		DistanceKm:            decimal.NewFromFloat(trip.Route.Distance).Div(decimal.NewFromInt(1000)),
		PickupLat:             trip.Route.Pickup.Coordinates.Lat(),
		PickupLng:             trip.Route.Pickup.Coordinates.Lon(),
	}
	if err := analytics.SendEvent(ctx, s.queue, tripEvent); err != nil {
		return nil, status.Error(codes.Internal, "internal server error")
	}

	return &pb.StartTripResponse{
		TripId: trip.ID.Hex(),
	}, nil
}

func (s *TripService) GetTripHistory(ctx context.Context, req *pb.TripHistoryRequest) (*pb.TripHistoryResponse, error) {
	tripModels, err := s.repo.GetUserTripHistory(ctx, req.UserId)
	if err != nil {
		return nil, status.Error(codes.Internal, "internal server error")
	}

	return &pb.TripHistoryResponse{
		Trips: contracts.MapTripModels(tripModels),
	}, nil
}

func (s *TripService) GetRegionBounds(ctx context.Context, req *pb.RegionBoundsRequest) (*pb.RegionBoundsResponse, error) {
	if !validCoordinateRange(req.Pickup) {
		return nil, status.Error(codes.InvalidArgument, util.ErrInvalidCoordinates.Error())
	}

	pickupCoords := orb.Point{req.Pickup.Longitude, req.Pickup.Latitude}
	region, err := s.repo.GetRegionBounds(ctx, pickupCoords)
	if err != nil {
		if err == util.ErrUnsupportedLocation {
			return &pb.RegionBoundsResponse{
				Unavailable: true,
				Error:       err.Error(),
			}, nil
		}
		return nil, status.Error(codes.Internal, "internal server error")
	}

	return &pb.RegionBoundsResponse{
		RegionId:     region.ID.Hex(),
		MinLongitude: region.Boundary.Coordinates.Bound().Min.Lon(),
		MinLatitude:  region.Boundary.Coordinates.Bound().Min.Lat(),
		MaxLongitude: region.Boundary.Coordinates.Bound().Max.Lon(),
		MaxLatitude:  region.Boundary.Coordinates.Bound().Max.Lat(),
	}, nil
}
