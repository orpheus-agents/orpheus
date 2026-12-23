//go:build integration

package store

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus/internal/session"
)

func TestServiceAdmissionSelectionsAndReplay(t *testing.T) {
	s := fixture(t)
	s.Settings.HarnessEnvAllowlist = []string{"SHARED"}
	var want []session.ServiceRef
	for _, code := range []string{"a", "b"} {
		body := fmt.Sprintf(`{"code":%q,"name":"Test","description":"Test service","delivery":"direct","endpoint":"https://example.test","environment":{"HOST":{"from":"endpoint"}},"credentials":{"key":"SHARED"},"secrets":{"key":"private"}}`, code)
		service, err := s.SaveService(t.Context(), nil, []byte(body))
		if err != nil {
			t.Fatal(err)
		}
		want = append(want, session.ServiceRef{Code: code, ID: &service.ID})
	}
	req := request()
	req.Create.Configuration.Sandbox.Services = []string{"b", "a"}
	req.Create.Configuration.Sandbox.EnvFrom = []string{"SHARED"}
	req.Create.Services = []string{"b", "a"}
	var wg sync.WaitGroup
	results := make(chan session.Acceptance, 8)
	for range 8 {
		wg.Go(func() {
			a, err := s.Accept(t.Context(), req)
			if err != nil {
				t.Error(err)
				return
			}
			results <- a
		})
	}
	wg.Wait()
	close(results)
	var accepted session.Acceptance
	for a := range results {
		if accepted.SessionID == uuid.Nil {
			accepted = a
		}
		if a != accepted {
			t.Fatal("concurrent replay split", accepted, a)
		}
	}
	if accepted.SessionID == uuid.Nil {
		t.Fatal("no accepted request")
	}
	get := func() {
		t.Helper()
		r, err := s.Session(t.Context(), accepted.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(r.Configuration.Sandbox.Services, want) || !slices.Equal(r.Configuration.Sandbox.EnvFrom, []string{"SHARED"}) {
			t.Fatal(r.Configuration)
		}
		run, err := s.Run(t.Context(), accepted.SessionID, accepted.RunID)
		if err != nil || !reflect.DeepEqual(run.Services, want) || len(run.EnvFrom) != 0 {
			t.Fatal(run, err)
		}
	}
	get()
	req.Create.Services = []string{"a", "b"}
	req.Create.Configuration.Sandbox.Services = []string{"a", "b"}
	if _, err := s.SaveService(t.Context(), want[0].ID, []byte(`{"name":"Changed"}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteService(t.Context(), *want[1].ID); err != nil {
		t.Fatal(err)
	}
	want[1].ID = nil
	// Simulate a fresh process with a different catalog and the same storage.
	restarted := *s
	again, err := restarted.Accept(t.Context(), req)
	if err != nil || again != accepted {
		t.Fatal("catalog-dependent replay", again, err)
	}
	get()
	req.Create.Services = []string{"a"}
	_, err = s.Accept(t.Context(), req)
	requireCode(t, err, "idempotency_conflict")
	req.Create.Services = []string{"a", "b"}
	req.Create.Configuration.Sandbox.Services = []string{"a"}
	_, err = s.Accept(t.Context(), req)
	requireCode(t, err, "idempotency_conflict")
	req.Key = uuid.New()
	_, err = s.Accept(t.Context(), req)
	requireCode(t, err, "unknown_service")
	events, err := s.Events(t.Context(), accepted.SessionID, "0", 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events.Items {
		if strings.Contains(string(event.Data), "private") {
			t.Fatal("secret in event")
		}
		if event.Type == "run.updated" {
			var run session.Run
			if err := json.Unmarshal(event.Data, &run); err != nil || len(run.Services) != 2 {
				t.Fatal(run, err)
			}
		}
	}
	if _, err := s.Cancel(t.Context(), accepted.SessionID, accepted.RunID); err != nil {
		t.Fatal(err)
	}
	nextReq := Admission{SessionID: accepted.SessionID, Key: uuid.New(), Messages: []session.TextMessage{{Text: "next"}}, Services: []string{"a"}}
	next, err := s.Accept(t.Context(), nextReq)
	if err != nil {
		t.Fatal(err)
	}
	nextRun, err := s.Run(t.Context(), next.SessionID, next.RunID)
	if err != nil || len(nextRun.Services) != 1 || nextRun.Services[0].Code != "a" || len(nextRun.EnvFrom) != 0 {
		t.Fatal(nextRun, err)
	}
	if err := s.DeleteService(t.Context(), *want[0].ID); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Accept(t.Context(), nextReq); err != nil || got != next {
		t.Fatal(got, err)
	}
	nextReq.Services = nil
	_, err = s.Accept(t.Context(), nextReq)
	requireCode(t, err, "idempotency_conflict")
}

func TestEmptyServicesPreserveLegacyFingerprint(t *testing.T) {
	// Historical input with no service fields; adding empty arrays must not
	// change its idempotency digest. Non-empty selection must change it.
	a := request()
	a.Messages = a.Create.Messages
	before, err := fingerprint(a)
	const legacy = "f9fc0d8988388e8b3413e42bd7b248d7e4a0cfded930b777dccaea7e6580ddb7"
	if err != nil || before != legacy {
		t.Fatal("legacy request fingerprint changed", before, err)
	}
	a.Services = []string{}
	a.Create.Configuration.Sandbox.Services = []string{}
	after, err := fingerprint(a)
	if err != nil || before != after {
		t.Fatal(before, after, err)
	}
	a.Services = []string{"a"}
	changed, err := fingerprint(a)
	if err != nil || changed == before {
		t.Fatal(changed, err)
	}
}

func TestServiceSearchASCII(t *testing.T) {
	folded, from, to := serviceSearch("keys", false)
	if folded != "keys" || from != "KEYS" || to != "keys" {
		t.Fatal(folded, from, to)
	}
	_, from, _ = serviceSearch("keys", true)
	if !strings.Contains(from, "K") || !strings.Contains(from, "ſ") {
		t.Fatal(from)
	}
}
