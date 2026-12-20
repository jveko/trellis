package store_test

import (
	"reflect"
	"testing"
	"time"

	"github.com/jveko/trellis/internal/store"
)

func TestLoadProviderStatesEmpty(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	if err := st.SaveProviderStates(nil); err != nil {
		t.Fatalf("SaveProviderStates(nil) error = %v", err)
	}
	if err := st.SaveProviderStates([]store.ProviderState{}); err != nil {
		t.Fatalf("SaveProviderStates(empty) error = %v", err)
	}
	states, err := st.LoadProviderStates()
	if err != nil {
		t.Fatalf("LoadProviderStates() error = %v", err)
	}
	if len(states) != 0 {
		t.Fatalf("LoadProviderStates() = %+v, want empty", states)
	}
}

func TestProviderStateRoundTripAndUpsert(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	t1 := time.UnixMilli(1_800_000_000_123).UTC()
	t2 := time.UnixMilli(1_800_000_100_456).UTC()
	t3 := time.UnixMilli(1_800_000_200_789).UTC()
	input := []store.ProviderState{
		{Provider: "tavily", HealthJSON: `{"successes":3}`, BreakerJSON: `{"state":"closed"}`, UpdatedAt: t1},
		{Provider: "brave", HealthJSON: `{"successes":1}`, BreakerJSON: `{"state":"open"}`, UpdatedAt: t2},
		{Provider: "exa", HealthJSON: "", BreakerJSON: "", UpdatedAt: time.Time{}},
	}
	if err := st.SaveProviderStates(input); err != nil {
		t.Fatalf("SaveProviderStates() error = %v", err)
	}

	loaded, err := st.LoadProviderStates()
	if err != nil {
		t.Fatalf("LoadProviderStates() error = %v", err)
	}
	if len(loaded) != 3 {
		t.Fatalf("LoadProviderStates() len = %d, want 3", len(loaded))
	}
	wantOrder := []string{"brave", "exa", "tavily"}
	for i, wantProvider := range wantOrder {
		if loaded[i].Provider != wantProvider {
			t.Fatalf("LoadProviderStates()[%d].Provider = %q, want %q (ordered by provider)", i, loaded[i].Provider, wantProvider)
		}
	}
	byProvider := make(map[string]store.ProviderState, len(loaded))
	for _, state := range loaded {
		byProvider[state.Provider] = state
	}
	if got := byProvider["tavily"]; got.HealthJSON != `{"successes":3}` || got.BreakerJSON != `{"state":"closed"}` ||
		!got.UpdatedAt.Equal(t1) || got.UpdatedAt.Location() != time.UTC {
		t.Fatalf("tavily state = %+v, want round-tripped values at %v UTC", got, t1)
	}
	if got := byProvider["brave"]; got.HealthJSON != `{"successes":1}` || got.BreakerJSON != `{"state":"open"}` ||
		!got.UpdatedAt.Equal(t2) {
		t.Fatalf("brave state = %+v, want round-tripped values at %v", got, t2)
	}
	if got := byProvider["exa"]; got.HealthJSON != "" || got.BreakerJSON != "" || !got.UpdatedAt.IsZero() {
		t.Fatalf("exa state = %+v, want empty JSON and zero timestamp", got)
	}

	update := []store.ProviderState{
		{Provider: "tavily", HealthJSON: `{"successes":10}`, BreakerJSON: `{"state":"half-open"}`, UpdatedAt: t3},
		{Provider: "firecrawl", HealthJSON: `{"successes":0}`, BreakerJSON: `{"state":"closed"}`, UpdatedAt: t3},
	}
	if err := st.SaveProviderStates(update); err != nil {
		t.Fatalf("SaveProviderStates(upsert) error = %v", err)
	}
	loaded, err = st.LoadProviderStates()
	if err != nil {
		t.Fatalf("LoadProviderStates() after upsert error = %v", err)
	}
	if len(loaded) != 4 {
		t.Fatalf("LoadProviderStates() len after upsert = %d, want 4", len(loaded))
	}
	wantOrder = []string{"brave", "exa", "firecrawl", "tavily"}
	var gotOrder []string
	for _, state := range loaded {
		gotOrder = append(gotOrder, state.Provider)
	}
	if !reflect.DeepEqual(gotOrder, wantOrder) {
		t.Fatalf("provider order after upsert = %v, want %v", gotOrder, wantOrder)
	}
	byProvider = make(map[string]store.ProviderState, len(loaded))
	for _, state := range loaded {
		byProvider[state.Provider] = state
	}
	if got := byProvider["tavily"]; got.HealthJSON != `{"successes":10}` ||
		got.BreakerJSON != `{"state":"half-open"}` || !got.UpdatedAt.Equal(t3) {
		t.Fatalf("tavily state after upsert = %+v, want updated values at %v", got, t3)
	}
	if got := byProvider["brave"]; got.HealthJSON != `{"successes":1}` || !got.UpdatedAt.Equal(t2) {
		t.Fatalf("brave state after upsert = %+v, want untouched state", got)
	}
}
