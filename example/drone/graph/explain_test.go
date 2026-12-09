package graph

import (
	"strings"
	"testing"

	"github.com/aq35/gqllite-lab/example/drone/fleet"
)

// Explain に取得元・Policy・権限が出る（監査用）。
func TestExplain(t *testing.T) {
	text := newEngine(t, fleet.Fixture()).Explain().Text()
	for _, want := range []string{
		"Query.drones  [listFrom]  policy=drone.visible  -> source:fleet.ListDrones",
		"Query.drone  [lookupFrom]  policy=drone.visible  -> source:fleet.GetDrones",
		"Drone.maintenanceNote  [computed]  permission=drone.maintenance:read",
		"Drone.flights  [hasManyFrom]  policy=drone.visible  -> source:fleet.FlightsByDrone",
		"Flight.drone  [belongsToFrom]  policy=drone.visible  -> source:fleet.GetDrones",
		"Query.viewer  [rootValue]",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
}
