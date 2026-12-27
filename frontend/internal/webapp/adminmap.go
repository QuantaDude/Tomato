package webapp

import (
	"fmt"
	"net/http"
	"sort"
	"time"
)

// adminMapBridge is the #map-data bridge: the same shape _patch-fleet.js
// reads, marshalled straight from the shared helpers so the server-side
// fallback list and the JS markers can never disagree.
type adminMapBridge struct {
	Zone        string          `json:"zone,omitempty"`
	CityLat     float64         `json:"cityLat"`
	CityLng     float64         `json:"cityLng"`
	Riders      []adminRiderPos `json:"riders"`
	Restaurants []adminMapSpot  `json:"restaurants"`
	Drops       []adminMapDrop  `json:"drops"`
}

// adminFleetEntry is one row of the no-JS fallback list under the map.
type adminFleetEntry struct {
	Email      string
	EmailShort string
	Position   string
	LastSeen   string
}

// adminMapData feeds the live fleet map page.
type adminMapData struct {
	Common
	Bridge      adminMapBridge
	Fleet       []adminFleetEntry
	UpdatedWhen string
}

// adminMapPage renders the live fleet map: the Leaflet stage, the live
// toolbar and the server-rendered rider list that answers without JS.
func (s *Server) adminMapPage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	restaurants, err := s.restaurantsForMap(ctx)
	if err != nil {
		s.log.Error("load restaurants for map", "error", err)
		s.renderError(w, r, http.StatusInternalServerError,
			"We could not load the live map. Please try again.")
		return
	}
	drops, err := s.activeDrops(ctx)
	if err != nil {
		s.log.Error("load drop-offs for map", "error", err)
		s.renderError(w, r, http.StatusInternalServerError,
			"We could not load the live map. Please try again.")
		return
	}
	// a failing geo index degrades to an empty fleet, not a dead page
	fleet, err := s.fleetPositions(ctx)
	if err != nil {
		s.log.Error("load fleet positions", "error", err)
		fleet = nil
	}
	records, err := s.adminRiderRows(ctx)
	if err != nil {
		s.log.Error("load rider emails for map", "error", err)
		s.renderError(w, r, http.StatusInternalServerError,
			"We could not load the live map. Please try again.")
		return
	}

	data := adminMapData{
		Common: s.adminCommon(r, "Live map", "map"),
		Fleet:  fleetEntries(fleet, records, time.Now()),
	}
	data.Bridge = adminMapBridge{
		Zone:        s.zone().String(),
		CityLat:     s.cityLat,
		CityLng:     s.cityLng,
		Riders:      fleet,
		Restaurants: restaurants,
		Drops:       drops,
	}
	data.UpdatedWhen = time.Now().In(s.zone()).Format("15:04")
	s.renderPage(w, "admin-map.gohtml", http.StatusOK, data)
}

// fleetEntries words the fallback list: each rider's short email, last
// position and last seen, sorted by email for a stable read.
func fleetEntries(fleet []adminRiderPos, records []riderRecord, now time.Time) []adminFleetEntry {
	emails := make(map[string]string, len(records))
	for _, rec := range records {
		emails[rec.ID] = rec.Email
	}
	entries := make([]adminFleetEntry, 0, len(fleet))
	for _, pos := range fleet {
		email := emails[pos.ID]
		short := emailLocal(email)
		if short == "" {
			// a geo member with no riders row still deserves a label
			short = shortID(pos.ID)
		}
		entries = append(entries, adminFleetEntry{
			Email:      email,
			EmailShort: short,
			Position:   fmt.Sprintf("%.4f, %.4f", pos.Lat, pos.Lng),
			LastSeen:   seenWords(pos.Ts, now),
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].EmailShort < entries[j].EmailShort
	})
	return entries
}

// shortID is the eight-character form the console labels riders by.
func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}
