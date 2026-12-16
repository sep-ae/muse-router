package router

import (
	"context"
	"testing"

	"muse-router/internal/config"
)

func testRouter() *Router {
	cfg := config.Config{
		AgentIDs: map[string]string{"freiren": "111", "budi": "222", "claude": "333"},
		IDToName: map[string]string{"111": "freiren", "222": "budi", "333": "claude"},
		Aliases: map[string]string{
			"freiren": "freiren", "frieren": "freiren", "budi": "budi",
			"claude": "claude", "cloude": "claude", "claouder": "claude",
		},
		Reviewer:        "freiren",
		MaxLoadPerAgent: 3,
	}
	return New(cfg)
}

func TestOwnerRoutesToMandorFallback(t *testing.T) {
	r := testRouter()
	dec := r.RouteOwnerMessage(context.Background(),
		"frieren coba suruh budi cek cuaca dan cloude coding aplikasi kasir", "", nil, false)

	if dec.Intent != IntentAssign || len(dec.Tasks) != 1 {
		t.Fatalf("expected 1 mandor task, got %+v", dec)
	}
	if dec.Tasks[0].Agent != "freiren" {
		t.Errorf("expected mandor freiren, got %s", dec.Tasks[0].Agent)
	}
}

func TestParseMandorDelegationsSplitsWorkers(t *testing.T) {
	r := testRouter()
	tasks := r.ParseMandorDelegations("@budi cek cuaca @claude coding aplikasi kasir")
	if len(tasks) != 2 {
		t.Fatalf("expected 2 worker delegations, got %+v", tasks)
	}
	if tasks[0].Agent != "budi" || tasks[0].Description != "cek cuaca" {
		t.Errorf("task[0] = %+v, want budi: cek cuaca", tasks[0])
	}
	if tasks[1].Agent != "claude" || tasks[1].Description != "coding aplikasi kasir" {
		t.Errorf("task[1] = %+v, want claude: coding aplikasi kasir", tasks[1])
	}
}
