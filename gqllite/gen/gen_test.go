package gen

import (
	"strings"
	"testing"
)

func TestGoName(t *testing.T) {
	for in, want := range map[string]string{
		"id": "ID", "displayName": "DisplayName", "carrierId": "CarrierID", "max_payload_kg": "MaxPayloadKg",
		"etaTo": "ETATo", "url": "URL", "x": "X",
	} {
		if got := goName(in); got != want {
			t.Errorf("goName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFields(t *testing.T) {
	src, err := Fields(`type Query { item(id: ID!): Item } type Item { id: ID! displayName: String }`, "schema")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"TypeItem  = \"Item\"", "DisplayName: \"displayName\"", "Item: \"item\""} {
		if !strings.Contains(string(src), want) {
			t.Errorf("missing %q in\n%s", want, src)
		}
	}
	if _, err := Fields(`type Query { a_b: Int aB: Int }`, "schema"); err == nil {
		t.Error("name collision not reported")
	}
}
