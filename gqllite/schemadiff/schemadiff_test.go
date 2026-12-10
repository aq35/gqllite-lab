package schemadiff

import (
	"strings"
	"testing"
)

const base = `
type Query { drone(id: ID!): Drone drones(first: Int, status: Status = ACTIVE): [Drone!]! search(filter: Filter): [Drone!] }
type Drone implements Node { id: ID! name: String! battery: Int note: String model: String tags: [String!] }
interface Node { id: ID! }
enum Status { ACTIVE RETIRED }
union Thing = Drone
input Filter { name: String limit: Int! }
`

func TestDiff(t *testing.T) {
	next := `
type Query { drone(id: ID!, at: String!): Drone drones(first: Int, status: Status = RETIRED, after: String): [Drone]! search(filter: Filter): [Drone!] fleet: String }
type Drone implements Node { id: ID! name: String battery: Int! model: Int tags: [String!] @deprecated(reason: "use labels") labels: [String!] }
interface Node { id: ID! }
enum Status { ACTIVE PAUSED }
union Thing = Drone | Pilot
type Pilot { id: ID! }
input Filter { name: String limit: Int region: String! }
`
	cs, err := Diff(base, next)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, c := range cs {
		lines = append(lines, c.String())
	}
	got := strings.Join(lines, "\n")
	want := strings.TrimSpace(`
BREAKING  Drone.model: type changed from String to Int
BREAKING  Drone.name: type changed from String! to String
BREAKING  Drone.note: field removed
BREAKING  Filter.region: required input field added
BREAKING  Query.drone(at): required argument added
BREAKING  Query.drones: type changed from [Drone!]! to [Drone]!
BREAKING  Status.RETIRED: enum value removed
DANGEROUS Query.drones(status): default changed from ACTIVE to RETIRED
DANGEROUS Status.PAUSED: enum value added (exhaustive switches in clients see an unknown value)
DANGEROUS Thing: union member Pilot added
SAFE      Drone.battery: type narrowed from Int to Int!
SAFE      Drone.labels: field added
SAFE      Drone.tags: deprecated: use labels
SAFE      Filter.limit: type widened from Int! to Int
SAFE      Pilot: type added
SAFE      Query.drones(after): optional argument added
SAFE      Query.fleet: field added`)
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if !HasBreaking(cs) {
		t.Error("HasBreaking = false")
	}
	same, _ := Diff(base, base)
	if len(same) != 0 {
		t.Errorf("no change: %v", same)
	}
	if _, err := Diff(base, "type Query {"); err == nil {
		t.Error("invalid schema accepted")
	}
}
