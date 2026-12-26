package assistantwire

import (
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"testing"
)

func TestValidUIPlacementOptionalQueries(t *testing.T) {
	for _, tc := range []struct {
		key   string
		valid func(url.Values) bool
	}{
		{UIPlacementTimelineQuery, ValidUIPlacementTimelineQuery},
		{UIPlacementComposerSlotsQuery, ValidUIPlacementComposerSlotsQuery},
	} {
		for _, query := range []url.Values{{}, {tc.key: {"1"}}} {
			if !tc.valid(query) {
				t.Errorf("%s rejected %q", tc.key, query)
			}
		}
		for _, query := range []url.Values{{tc.key: {""}}, {tc.key: {"0"}}, {tc.key: {"true"}}, {tc.key: {"1", "1"}}} {
			if tc.valid(query) {
				t.Errorf("%s accepted %q", tc.key, query)
			}
		}
	}
}

func TestValidUIPlacementResolvedQuery(t *testing.T) {
	if !ValidUIPlacementResolvedQuery(url.Values{}) {
		t.Fatal("empty query rejected")
	}
	for _, host := range UIPlacementHosts {
		if !ValidUIPlacementResolvedQuery(url.Values{UIPlacementResolvedQuery: {string(host)}}) {
			t.Errorf("valid host %q rejected", host)
		}
	}
	for _, query := range []url.Values{
		{UIPlacementResolvedQuery: {""}},
		{UIPlacementResolvedQuery: {"desktop"}},
		{UIPlacementResolvedQuery: {"web:regular"}},
		{UIPlacementResolvedQuery: {"web", "ios"}},
	} {
		if ValidUIPlacementResolvedQuery(query) || ValidUIPlacementQueries(query) {
			t.Errorf("invalid resolved query accepted: %q", query)
		}
	}
	if !ValidUIPlacementQueries(url.Values{UIPlacementTimelineQuery: {"1"}, UIPlacementComposerSlotsQuery: {"1"}, UIPlacementResolvedQuery: {"web"}}) {
		t.Fatal("valid combined placement queries rejected")
	}
	if UIPlacementQueriesSupported(url.Values{UIPlacementResolvedQuery: {"web"}}, []string{CapabilityUIPlacementsV1, CapabilityUIPlacementsEntryPresentationV1}) {
		t.Fatal("resolved query allowed without ui_placements_resolved_v1")
	}
	if !UIPlacementQueriesSupported(url.Values{"view": {CapabilityUIPlacementsEntryPresentationV1}, UIPlacementResolvedQuery: {"web"}}, []string{CapabilityUIPlacementsEntryPresentationV1, CapabilityUIPlacementsResolvedV1}) {
		t.Fatal("resolved query rejected when capabilities are present")
	}
}

func TestUIPlacementCapabilitiesIncludesNegotiatedExtrasOnlyWhenPresent(t *testing.T) {
	all := []string{
		CapabilityUIPlacementsEntryPresentationV1, CapabilityUIPlacementsTimelineV1, CapabilityUIPlacementsComposerSlotsV1, CapabilityUIPlacementsResolvedV1, CapabilityUIPlacementsPlanV1,
	}
	if got := UIPlacementCapabilities(all); len(got) != 6 {
		t.Fatalf("capabilities = %v", got)
	}
	if got := UIPlacementCapabilities(nil); len(got) != 1 || got[0] != CapabilityUIPlacementsV1 {
		t.Fatalf("base capabilities = %v", got)
	}
	// Unimplemented convergence capabilities are never advertised yet.
	future := append(slices.Clone(all), CapabilityUIPlacementsTimelineV2)
	got := UIPlacementCapabilities(future)
	for _, unreleased := range []string{CapabilityUIPlacementsTimelineV2} {
		if slices.Contains(got, unreleased) {
			t.Fatalf("unimplemented capability %q advertised in %v", unreleased, got)
		}
	}
}

func TestUIPlacementStateOmitsResolvedWhenUnset(t *testing.T) {
	data, err := json.Marshal(UIPlacementState{
		Effective: []UIPlacementBucket{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"resolved"`) {
		t.Fatalf("legacy state unexpectedly serialized resolved: %s", data)
	}
}

func TestUIPlacementPlanRouteAndCapabilityGating(t *testing.T) {
	if !IsUIPlacementCapability(CapabilityUIPlacementsPlanV1) {
		t.Fatalf("%s must be reserved as a UI placement capability", CapabilityUIPlacementsPlanV1)
	}
	if !IsUIPlacementRoute(RouteUIPlacementsPlanGet) {
		t.Fatalf("%s must be recognized as a UI placement route", RouteUIPlacementsPlanGet)
	}
	baseCaps := []string{
		CapabilityUIPlacementsV1,
		CapabilityUIPlacementsEntryPresentationV1,
		CapabilityUIPlacementsComposerSlotsV1,
		CapabilityUIPlacementsResolvedV1,
	}
	planQuery := url.Values{
		"view":                        {CapabilityUIPlacementsEntryPresentationV1},
		UIPlacementComposerSlotsQuery: {"1"},
		UIPlacementPlanScopeQuery:     {"web:regular"},
		UIPlacementPlanSourceQuery:    {"recommendation"},
	}
	if UIPlacementCapabilitiesMet(RouteUIPlacementsPlanGet, planQuery, baseCaps) {
		t.Fatal("plan route allowed without ui_placements_plan_v1")
	}
	withPlan := append(slices.Clone(baseCaps), CapabilityUIPlacementsPlanV1)
	if !UIPlacementCapabilitiesMet(RouteUIPlacementsPlanGet, planQuery, withPlan) {
		t.Fatal("plan route rejected when ui_placements_plan_v1 and view capabilities are present")
	}
	if UIPlacementCapabilitiesMet(RouteUIPlacementsPlanGet, planQuery, []string{CapabilityUIPlacementsV1, CapabilityUIPlacementsPlanV1}) {
		t.Fatal("plan route with view/composer_slots query allowed without view capabilities")
	}
}
