package hours

import (
	"testing"
	"time"

	"mediateca-station/internal/hub"
)

func TestOpenAtInsideMondayWindow(t *testing.T) {
	raw := map[string][]hub.HoursWindow{
		"mon": {{Start: "09:00", End: "18:00"}},
	}
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	if !OpenAt("UTC", raw, now) {
		t.Fatal("expected open")
	}
}

func TestGapIsQuietNotNight(t *testing.T) {
	raw := map[string][]hub.HoursWindow{
		"mon": {{Start: "09:00", End: "13:00"}, {Start: "14:00", End: "18:00"}},
	}
	now := time.Date(2026, 12, 28, 13, 30, 0, 0, time.UTC)
	if OpenAt("UTC", raw, now) {
		t.Fatal("gap must be closed")
	}
	if NightStarted("UTC", raw, now) {
		t.Fatal("gap is not night")
	}
}

func TestNightStartsAtLastClose(t *testing.T) {
	raw := map[string][]hub.HoursWindow{
		"mon": {{Start: "09:00", End: "18:00"}},
	}
	now := time.Date(2026, 12, 28, 18, 0, 0, 0, time.UTC)
	if !NightStarted("UTC", raw, now) {
		t.Fatal("expected night")
	}
}

func TestEmptyHoursNotOpenNotNight(t *testing.T) {
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	if OpenAt("UTC", nil, now) {
		t.Fatal("empty hours must not be open")
	}
	if NightStarted("UTC", nil, now) {
		t.Fatal("empty hours must not be night")
	}
	if OpenAt("UTC", map[string][]hub.HoursWindow{}, now) {
		t.Fatal("empty map must not be open")
	}
	if NightStarted("UTC", map[string][]hub.HoursWindow{}, now) {
		t.Fatal("empty map must not be night")
	}
}
