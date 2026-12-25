package util

import (
	"time"
	_ "time/tzdata" // embed the timezone database for minimal container images

	"github.com/rs/zerolog/log"
)

// LagosLocation returns the timezone Wayfare operates in. The fallback is exact,
// because Nigeria is on UTC+1 all year.
func LagosLocation() *time.Location {
	location, err := time.LoadLocation("Africa/Lagos")
	if err != nil {
		log.Warn().Err(err).Msg("failed to load Africa/Lagos timezone, falling back to a fixed offset")
		return time.FixedZone("WAT", 60*60)
	}

	return location
}
