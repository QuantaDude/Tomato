// Package geo holds the distance and travel-time primitives of the
// dispatch and ETA maths (ARCHITECTURE section 8): haversine distance
// and the road-adjusted travel time derived from it.
package geo

import (
	"math"
	"time"
)

// Section 8's model: straight-line distance times the road factor,
// ridden at 20 km/h.
const (
	RoadFactor    = 1.3
	RiderSpeedKmH = 20.0
)

// earthRadiusM is the mean radius the haversine formula assumes.
const earthRadiusM = 6371000.0

// DistanceM returns the haversine distance between two points in metres.
func DistanceM(lat1, lng1, lat2, lng2 float64) float64 {
	degrees := math.Pi / 180
	phi1, phi2 := lat1*degrees, lat2*degrees
	dPhi := (lat2 - lat1) * degrees
	dLambda := (lng2 - lng1) * degrees
	sinPhi, sinLambda := math.Sin(dPhi/2), math.Sin(dLambda/2)
	a := sinPhi*sinPhi + math.Cos(phi1)*math.Cos(phi2)*sinLambda*sinLambda
	return 2 * earthRadiusM * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))
}

// TravelTime is how long a rider needs for a straight-line distance:
// the metres times RoadFactor at RiderSpeedKmH (section 8). It rounds to
// whole seconds so the promised_at interval stays exact in SQL.
func TravelTime(distanceM float64) time.Duration {
	speedMPS := RiderSpeedKmH * 1000 / 3600
	seconds := math.Round(distanceM * RoadFactor / speedMPS)
	return time.Duration(seconds) * time.Second
}
