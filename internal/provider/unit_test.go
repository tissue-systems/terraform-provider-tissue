package provider

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func TestChannelNameProblem(t *testing.T) {
	ok := []string{"deploys", "db-1", "nightly backup", "café", "2fa.codes", "a_b"}
	for _, name := range ok {
		if p := channelNameProblem(name); p != "" {
			t.Errorf("%q: %s", name, p)
		}
	}
	bad := map[string]string{
		"":                      "empty",
		"Deploys":               "lowercase",
		" deploys":              "start with a space",
		"deploys ":              "end with a space",
		"two  spaces":           "two spaces",
		"-dash":                 "starts with a letter",
		"slash/no":              "can't be used",
		"cafe\u0301":            "NFC",
		strings.Repeat("x", 33): "at most 32",
	}
	for name, want := range bad {
		p := channelNameProblem(name)
		if !strings.Contains(p, want) {
			t.Errorf("%q: got %q, want it to mention %q", name, p, want)
		}
	}
}

func TestOverrideBounds(t *testing.T) {
	start, ok := overrideStart("2026-12-24")
	if !ok || start.Format("2006-01-02T15:04") != "2026-12-24T00:00" {
		t.Fatalf("date start: %v %v", start, ok)
	}
	end, ok := overrideEnd("2026-12-24")
	if !ok || end.Format("2006-01-02T15:04") != "2026-12-25T00:00" {
		t.Fatalf("date end covers the whole day: %v %v", end, ok)
	}
	if _, ok := overrideStart("2026-12-24T09:30"); !ok {
		t.Error("local time refused")
	}
	for _, s := range []string{"2026-12-24 09:30", "2026-12-24T09:30:00", "24/12/2026", "2026-12-24T9:30"} {
		if _, ok := overrideStart(s); ok {
			t.Errorf("%q accepted", s)
		}
	}
}

func TestOverrideYears(t *testing.T) {
	for _, s := range []string{"2000-01-01", "2000-01-01T00:00", "2100-12-31", "2100-12-31T23:59"} {
		if _, ok := overrideStart(s); !ok {
			t.Errorf("start %q refused", s)
		}
		if _, ok := overrideEnd(s); !ok {
			t.Errorf("end %q refused", s)
		}
	}
	for _, s := range []string{"1999-12-31", "1999-12-31T23:59", "2101-01-01", "2101-01-01T00:00", "0001-01-01", "9999-12-31"} {
		if _, ok := overrideStart(s); ok {
			t.Errorf("start %q accepted", s)
		}
		if _, ok := overrideEnd(s); ok {
			t.Errorf("end %q accepted", s)
		}
	}
	end, _ := overrideEnd("2100-12-31")
	if got := end.Format("2006-01-02T15:04"); got != "2101-01-01T00:00" {
		t.Errorf("a date-only end stops at %s, want the start of the next day", got)
	}

	var resp validator.StringResponse
	overrideBoundValidator{}.ValidateString(context.Background(),
		validator.StringRequest{Path: path.Root("start"), ConfigValue: types.StringValue("2101-01-01")}, &resp)
	if !resp.Diagnostics.HasError() || resp.Diagnostics[0].Summary() != "Year out of range" {
		t.Errorf("2101-01-01 passed the validator: %v", resp.Diagnostics)
	}
}

func TestScopeError(t *testing.T) {
	f := newFakeMast(t)
	c := NewClient(f.srv.URL, readToken, "test")

	_, err := c.CreateChannel(context.Background(), map[string]any{"name": "x", "kind": "channel"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 403 {
		t.Fatalf("want a 403, got %v", err)
	}
	if !strings.Contains(err.Error(), "needs the mast:write scope") {
		t.Errorf("the error doesn't name the scope: %s", err)
	}

	if _, err := c.Channels(context.Background()); err != nil {
		t.Errorf("a read with mast:read failed: %v", err)
	}
}

func TestRoleCeilingErrorKeepsServerMessage(t *testing.T) {
	err := &APIError{Method: "POST", Path: "/v1/mast/channels", Status: 403, Code: "forbidden",
		Message: "Role 'developer' cannot use scope 'mast:write'."}
	got := err.Error()
	if !strings.Contains(got, "Role 'developer'") || strings.Contains(got, "make a token") {
		t.Errorf("got %q", got)
	}
}

func TestNotFound(t *testing.T) {
	f := newFakeMast(t)
	c := NewClient(f.srv.URL, fullToken, "test")
	_, err := c.GetSchedule(context.Background(), "sc_missing")
	if !isNotFound(err) {
		t.Fatalf("want a 404, got %v", err)
	}
}

func TestFindSchedule(t *testing.T) {
	f := newFakeMast(t)
	c := NewClient(f.srv.URL, fullToken, "test")
	ctx := context.Background()
	a, err := c.CreateSchedule(ctx, map[string]any{"name": "primary"})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := c.FindSchedule(ctx, "primary"); err != nil || got.ID != a.ID {
		t.Fatalf("by name: %v %v", got, err)
	}
	if got, err := c.FindSchedule(ctx, a.ID); err != nil || got.Name != "primary" {
		t.Fatalf("by id: %v %v", got, err)
	}
	b, _ := c.CreateSchedule(ctx, map[string]any{"name": "primary"})
	_, err = c.FindSchedule(ctx, "primary")
	if err == nil || !strings.Contains(err.Error(), a.ID) || !strings.Contains(err.Error(), b.ID) {
		t.Fatalf("an ambiguous name should list both ids, got %v", err)
	}
}

// Refreshing N channels needs the channel list and the policy list N times;
// the client reads each once until something writes.
func TestListsReadOnceUntilAWrite(t *testing.T) {
	f := newFakeMast(t)
	c := NewClient(f.srv.URL, fullToken, "test")
	ctx := context.Background()
	var ids []string
	for _, name := range []string{"a", "b", "c"} {
		ch, err := c.CreateChannel(ctx, map[string]any{"name": name, "kind": "channel"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, ch.ID)
	}
	for _, id := range ids {
		if _, err := c.Channels(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := c.PolicyOf(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.count("GET /v1/mast/state"); n != 1 {
		t.Errorf("%d state reads for 3 channels, want 1", n)
	}
	if n := f.count("GET /v1/mast/policies"); n != 1 {
		t.Errorf("%d policy list reads for 3 channels, want 1", n)
	}

	po, err := c.CreatePolicy(ctx, map[string]any{"name": "p", "steps": []map[string]any{
		{"after_secs": 0, "target": map[string]string{"type": "everyone"}, "priority": "page"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.UpdateChannel(ctx, ids[0], map[string]any{"policy_id": po.ID, "name": "renamed"}); err != nil {
		t.Fatal(err)
	}
	if got, err := c.PolicyOf(ctx, ids[0]); err != nil || got != po.ID {
		t.Errorf("policy after the write: %q %v, want %s", got, err, po.ID)
	}
	list, err := c.Channels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(list, func(ch apiChannel) bool { return ch.Name == "renamed" }) {
		t.Error("the channel list wasn't read again after the rename")
	}
}

func TestZoneProblem(t *testing.T) {
	for _, tz := range []string{"", "UTC", "utc", "Z", "Europe/Berlin", "America/Los_Angeles", "+0530", "-08:00", "+14:00"} {
		if p := zoneProblem(tz); p != "" {
			t.Errorf("%q: %s", tz, p)
		}
	}
	for _, tz := range []string{"Europe/Berln", "Europe/Berlin!", "+53", "+2500", "+0999", "-1500", "local", "Local"} {
		if zoneProblem(tz) == "" {
			t.Errorf("%q accepted", tz)
		}
	}
}

func TestNilClientIsAnError(t *testing.T) {
	var c *Client
	if _, err := c.Channels(context.Background()); err == nil || !strings.Contains(err.Error(), "isn't configured yet") {
		t.Fatalf("got %v", err)
	}
	c.lockRotation("sc_1")()
}

func TestDuplicateProbeNamesTheOther(t *testing.T) {
	f := newFakeMast(t)
	c := NewClient(f.srv.URL, fullToken, "test")
	ctx := context.Background()

	first, err := c.CreateProbe(ctx, map[string]any{"target": "https://shop.acme.test/health"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.CreateProbe(ctx, map[string]any{"target": "https://shop.acme.test/health", "name": "again"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 409 || apiErr.Code != "duplicate_probe" {
		t.Fatalf("want a 409 duplicate_probe, got %v", err)
	}
	if apiErr.ExistingID != first.ID {
		t.Errorf("the error names %q, want %q", apiErr.ExistingID, first.ID)
	}
	if got := duplicateProbe(err); got != first.ID {
		t.Errorf("duplicateProbe gave %q, want %q", got, first.ID)
	}
	if got := duplicateProbe(&APIError{Status: 409, Code: "conflict", ExistingID: "pr_x"}); got != "" {
		t.Errorf("another 409 was read as a duplicate probe: %q", got)
	}
}

func TestFindProbe(t *testing.T) {
	f := newFakeMast(t)
	c := NewClient(f.srv.URL, fullToken, "test")
	ctx := context.Background()

	shop, err := c.CreateProbe(ctx, map[string]any{"target": "https://shop.acme.test/health", "name": "shop"})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/a", "/b"} {
		if _, err := c.CreateProbe(ctx, map[string]any{"target": "https://api.acme.test" + path, "name": "api"}); err != nil {
			t.Fatal(err)
		}
	}

	for _, ref := range []string{"shop", shop.ID} {
		if got, err := c.FindProbe(ctx, ref); err != nil || got.ID != shop.ID {
			t.Errorf("FindProbe(%q) = %v, %v", ref, got, err)
		}
	}
	if _, err := c.FindProbe(ctx, "nope"); err == nil || !strings.Contains(err.Error(), `no probe named "nope"`) {
		t.Errorf("a missing name gave %v", err)
	}
	if _, err := c.FindProbe(ctx, "api"); err == nil || !strings.Contains(err.Error(), "2 probes are named") {
		t.Errorf("a name two probes share gave %v", err)
	}
}

func TestProbeBodyRefusesUnknownFields(t *testing.T) {
	f := newFakeMast(t)
	c := NewClient(f.srv.URL, fullToken, "test")

	_, err := c.CreateProbe(context.Background(), map[string]any{"target": "https://shop.acme.test", "state": "up"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 400 {
		t.Fatalf("want a 400, got %v", err)
	}
}

func TestProbeHeaderProblem(t *testing.T) {
	for line, want := range map[string]string{
		"Accept: application/json": "",
		"X-Empty:":                 "",
		"Accept:application/json":  `stored as "Accept: application/json"`,
		" Accept: text/html":       `stored as "Accept: text/html"`,
		"Accept":                   "not a",
		": value":                  "not a",
		"A: b\r\nC: d":             "more than one line",
	} {
		got := probeHeaderProblem(line)
		if (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("%q: got %q, want %q", line, got, want)
		}
	}
}

func TestWeekdayNames(t *testing.T) {
	want := map[string]int64{"monday": 0, "tuesday": 1, "wednesday": 2, "thursday": 3, "friday": 4, "saturday": 5, "sunday": 6}
	for name, n := range want {
		if got := weekdayNumber(name); got != n {
			t.Errorf("weekdayNumber(%q) = %d, want %d", name, got, n)
		}
		if got := weekdayName(n); got != name {
			t.Errorf("weekdayName(%d) = %q, want %q", n, got, name)
		}
	}
	if got := weekdayNumber("Friday"); got != -1 {
		t.Errorf("weekdayNumber(Friday) = %d, want -1", got)
	}
	if got := weekdayName(7); got != "" {
		t.Errorf("weekdayName(7) = %q, want empty", got)
	}
}
