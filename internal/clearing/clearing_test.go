package clearing

import (
	"reflect"
	"testing"

	"fareweave/internal/events"
	"fareweave/internal/journey"
)

func TestDivideAggregatesBeforeRounding(t *testing.T) {
	leg := func(carrier string, weight int) journey.Leg {
		return journey.Leg{Board: events.Assignment{Carrier: carrier}, Weight: weight}
	}
	j := journey.Journey{
		Paid: 3,
		Legs: []journey.Leg{leg("birch", 1), leg("alder", 1), leg("alder", 1)},
	}
	// The two alder legs aggregate before either carrier gets rounded.
	if got, want := Divide(j), (Allocation{"alder": 2, "birch": 1}); !reflect.DeepEqual(got, want) {
		t.Fatalf("aggregated allocation: %v, want %v", got, want)
	}
	j.Paid = 1
	j.Legs = []journey.Leg{leg("birch", 1), leg("alder", 1)}
	if got, want := Divide(j), (Allocation{"alder": 1}); !reflect.DeepEqual(got, want) {
		t.Fatalf("equal remainders: %v, want %v", got, want)
	}
}
