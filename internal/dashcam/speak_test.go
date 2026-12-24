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
	if got := auth.TelemetryActor(as(id), names); got != "fms:Rina (Planner) ("+id+")" {
		t.Errorf("actor %q", got)
	}
	if got := auth.TelemetryActor(as("unknown"), names); got != "fms:(unknown)" {
		t.Errorf("actor without a name %q", got)
	}
	if got := auth.TelemetryActor(as("long"), names); len(got) > 200-len(id) || !strings.HasSuffix(got, "é (long)") {
		t.Errorf("a long name was not cut on a whole character: %q", got)
	}

	for actor, want := range map[string]string{
		"fms:Rina (Planner) (" + id + ")": "Rina (Planner)",
		"staging:fms:Rina (u1)":           "Rina",
		"fms:(" + id + ")":                "",
		"fms:user:42":                     "",
		"vanguard-team:someone (u1)":      "",
	} {
		got := actorName(actor)
		if (got == nil) != (want == "") || got != nil && *got != want {
			t.Errorf("name in %q = %v, want %q", actor, got, want)
		}
	}
}
