package main

import (
	"testing"
	"time"

	"github.com/robfig/cron/v3"
)

func TestDecimalOutput(t *testing.T) {
	for input, want := range map[string]string{"0": "0", "0.000001": "0.000001", "0.0000001": "1e-7", "-0.000000019": "-1.9e-8", "9999999999.9999999999": "9999999999.9999999999"} {
		if got := rateString(input); got != want {
			t.Errorf("rateString(%q)=%q, want %q", input, got, want)
		}
	}
}

func TestRefreshScheduleInCaracas(t *testing.T) {
	zone, err := time.LoadLocation("America/Caracas")
	if err != nil {
		t.Fatal(err)
	}
	schedule, err := cron.ParseStandard(refreshSchedule)
	if err != nil {
		t.Fatal(err)
	}
	current := time.Date(2026, 1, 10, 17, 9, 0, 0, zone)
	for _, want := range []string{"2026-01-10 17:10", "2026-01-10 19:10", "2026-01-10 23:10", "2026-01-11 17:10"} {
		current = schedule.Next(current)
		if current.Format("2006-01-02 15:04") != want {
			t.Fatalf("schedule returned %s, want %s", current, want)
		}
	}
}
