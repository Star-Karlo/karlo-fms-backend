package dashcam

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/karlo/fms-backend/internal/auth"
)

type people map[string]string

func (p people) UserName(_ context.Context, id string) (string, error) {
	if n, ok := p[id]; ok {
		return n, nil
	}
	return "", errors.New("auth is down")
}

func TestActorNamesTheSender(t *testing.T) {
	const id = "8a1f0f5e-0000-4000-8000-000000000001"
	names := people{id: "Rina (Planner)", "long": strings.Repeat("é", 200)}
	as := func(id string) context.Context {
		return auth.WithClaims(context.Background(), &auth.Claims{PlatformUserID: id})
	}
	if got := auth.TelemetryActor(as(id), 7, names); got != "fms:Rina (Planner) (company 7, "+id+")" {
		t.Errorf("actor %q", got)
	}
	if got := auth.TelemetryActor(as("unknown"), 7, names); got != "fms:(company 7, unknown)" {
		t.Errorf("actor without a name %q", got)
	}
	if got := auth.TelemetryActor(as("long"), 1<<62, names); len(got) > 200-len(id) || !strings.HasSuffix(got, "é (company 4611686018427387904, long)") {
		t.Errorf("a long name was not cut on a whole character: %q", got)
	}

	for actor, want := range map[string]struct {
		company int64
		name    string
	}{
		"fms:Rina (Planner) (company 7, " + id + ")": {7, "Rina (Planner)"},
		"staging:fms:Rina (company 7, u1)":           {7, "Rina"},
		"fms:(company 7, " + id + ")":                {7, ""},
		"fms:Rina (company 9, u1)\n (company 7, u2)": {7, "Rina (company 9, u1)\n"},
		"staging:fms:Rina (u1)":                      {},
		"fms:user:42":                                {},
		"vanguard-team:someone (company 7, u1)":      {},
	} {
		company, name := actorOf(actor)
		if company != want.company || (name == nil) != (want.name == "") || name != nil && *name != want.name {
			t.Errorf("%q read as company %d, name %v", actor, company, name)
		}
	}
}
