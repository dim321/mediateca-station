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

func TestOpenAtAsiaKrasnoyarsk(t *testing.T) {
	raw := map[string][]hub.HoursWindow{
		"mon": {{Start: "09:00", End: "18:00"}},
	}
	// 03:00 UTC is 10:00 in Asia/Krasnoyarsk (UTC+7).
	now := time.Date(2026, 12, 28, 3, 0, 0, 0, time.UTC)
	if !OpenAt("Asia/Krasnoyarsk", raw, now) {
		t.Fatal("expected open in Asia/Krasnoyarsk")
	}
	if OpenAt("UTC", raw, now) {
		t.Fatal("03:00 UTC must stay closed for a UTC 09:00 window")
	}
}

func TestUnloadableZoneIsUnknownHours(t *testing.T) {
	raw := map[string][]hub.HoursWindow{
		"mon": {{Start: "09:00", End: "18:00"}},
	}
	openNow := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	if OpenAt("Krasnoyarsk", raw, openNow) {
		t.Fatal("unloadable zone must not be treated as open UTC")
	}
	nightNow := time.Date(2026, 12, 28, 19, 0, 0, 0, time.UTC)
	if NightStarted("Krasnoyarsk", raw, nightNow) {
		t.Fatal("unloadable zone must not be treated as night UTC")
	}
}
