package main

import (
	"math"
	"testing"
	"time"

	ip2Map "git.ruekov.eu/ruakij/routingtabletowg/lib/iproute2mapping"
)

func TestParseID(t *testing.T) {
	for _, tt := range []struct {
		value string
		ok    bool
	}{
		{"-1", true},
		{"0", true},
		{"255", true},
		{"-5", false},
		{"442", false}, // would be taken as 186
		{"nope", false},
	} {
		if _, err := parseID(ip2Map.PROTOCOL, tt.value, math.MaxUint8); (err == nil) != tt.ok {
			t.Errorf("parseID(%s) error = %v", tt.value, err)
		}
	}
	if _, err := parseID(ip2Map.TABLE, "-7", math.MaxUint32); err == nil {
		t.Error("table -7 would select all tables")
	}
}

func TestParsePeriodic(t *testing.T) {
	for value, want := range map[string]time.Duration{"-1": -time.Second, "0": 0, "60": time.Minute} {
		if got, err := parsePeriodic(value); err != nil || got != want {
			t.Errorf("parsePeriodic(%s) = %v, %v, want %v", value, got, err, want)
		}
	}
	// The last one overflows a time.Duration
	for _, value := range []string{"-5", "60s", "10000000000"} {
		if got, err := parsePeriodic(value); err == nil {
			t.Errorf("parsePeriodic(%s) = %v, want an error", value, got)
		}
	}
}
