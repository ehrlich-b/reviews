package nag

import (
	"reflect"
	"testing"
)

// NAG_TEAM_CHANNELS: team=channelID[,...], an optional :name for the DM tag, e.g. sigma=C10000001.
func TestParseTeamChannels(t *testing.T) {
	got, err := ParseTeamChannels(" sigma=C10000001 , night owls=C123:#owls-reviews")
	if err != nil {
		t.Fatal(err)
	}
	want := []TeamChannel{{Team: "sigma", Channel: "C10000001", Tag: "#team-sigma"}, {Team: "night owls", Channel: "C123", Tag: "#owls-reviews"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if got, err := ParseTeamChannels(""); err != nil || len(got) != 0 {
		t.Fatalf("empty: %v %v", got, err)
	}
	for _, bad := range []string{"sigma", "=C1", "sigma=", "sigma=C1,Sigma=C2", "a=C1,b=C1"} {
		if _, err := ParseTeamChannels(bad); err == nil {
			t.Fatalf("%q: want an error", bad)
		}
	}
}
