package store

import "testing"

// A resolve timed before the incident started (results of different
// locations arriving out of order) closes it at its start, never before.
func TestResolveIncidentNotBeforeStart(t *testing.T) {
	s := openTest(t)
	m := &Monitor{Name: "m", Type: "http", Target: "http://x", IntervalSec: 60, Locations: []string{"local"}}
	if err := s.CreateMonitor(m); err != nil {
		t.Fatal(err)
	}
	const start = int64(1_800_000_027_000)
	if _, err := s.OpenIncident(m.ID, start, "timeout"); err != nil {
		t.Fatal(err)
	}
	if err := s.ResolveIncident(m.ID, start-27_000); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListIncidents(m.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].ResolvedAt != start {
		t.Fatalf("got %+v, want one incident resolved at its start %d", list, start)
	}

	// A resolve after the start keeps its own time.
	if _, err := s.OpenIncident(m.ID, start+60_000, "timeout"); err != nil {
		t.Fatal(err)
	}
	if err := s.ResolveIncident(m.ID, start+90_000); err != nil {
		t.Fatal(err)
	}
	list, err = s.ListIncidents(m.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].ResolvedAt != start+90_000 {
		t.Fatalf("got %+v, want the newest incident resolved at %d", list, start+90_000)
	}
}
