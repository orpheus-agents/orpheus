package config

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestBrokerConfiguration(t *testing.T) {
	basic := strings.Replace(directService, `delivery = "direct"`, "delivery = 'broker'\nbroker = {auth='basic'}", 1)
	for _, v := range []string{
		strings.Replace(basic, "141ef487-f553-4629-a792-9cdb928fee4e", "invalid", 1),
		strings.Replace(basic, "141ef487-f553-4629-a792-9cdb928fee4e", uuid.Nil.String(), 1),
		strings.Replace(basic, "id =", "#id =", 1),
		basic + strings.Replace(basic, "services.registry", "services.another", 1),
		basic + strings.NewReplacer("services.registry", "services.another", "141ef487", "241ef487").Replace(directService),
		strings.Replace(basic, "WORKER_TOKEN", "BROKER_SIGNING_KEY", 1),
		strings.Replace(basic, "'basic'", "'bearer'", 1),
		strings.Replace(basic, "'basic'", "'basic', header='X-Custom'", 1),
		strings.Replace(basic, "credentials.username", "credentials.key", 1),
		strings.Split(basic, "environment.")[0] + "environment.X='literal'",
		strings.Replace(basic, "'broker'", "'direct'", 1),
	} {
		if _, err := ReadDeployment(strings.NewReader(v)); err == nil {
			t.Fatalf("accepted %s", v)
		}
	}
	single := strings.Replace(basic, "credentials.username", "#credentials.username", 1)
	for _, header := range []string{"", "host", "X-Forwarded-Host", "Connection", "a:b", "AUthorization", "Transfer-Encoding", "invalid name"} {
		if _, err := ReadDeployment(strings.NewReader(strings.Replace(single, "'basic'", "'header',header='"+header+"'", 1))); err == nil {
			t.Fatal(header)
		}
	}
	for _, auth := range []string{"'bearer'", "'header',header='X-Test'"} {
		if _, err := ReadDeployment(strings.NewReader(strings.Replace(single, "'basic'", auth, 1))); err != nil {
			t.Fatal(err)
		}
	}
	p, err := ReadDeployment(strings.NewReader(basic))
	if err != nil {
		t.Fatal(err)
	}
	if len(p.EnvironmentAllowlist([]string{"WORKER_TOKEN", "BROKER_SIGNING_KEY"})) != 0 {
		t.Fatal("exposed credentials")
	}
	t.Setenv("BROKER_SIGNING_KEY", base64.URLEncoding.EncodeToString(make([]byte, 32)))
	for _, origin := range []string{"", "https://", "http://example.org", "https://broker/path", "https://example.org?x=1"} {
		t.Setenv("BROKER_PUBLIC_URL", origin)
		if p.setupWorker() == nil {
			t.Fatal(origin)
		}
	}
	t.Setenv("BROKER_PUBLIC_URL", "https://broker.example:9443")
	if err := p.setupWorker(); err != nil {
		t.Fatal(err)
	}
	input := EnvironmentInput{SessionID: uuid.New(), Services: []string{"registry"}}
	got, err := p.ResolveEnvironment(input, EnvironmentInput{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got["REGISTRY_USER"] != "broker" || got["URL"] != "https://broker.example:9443/path/v1" || got["REGISTRY"] != "broker.example:9443" || got["REGION"] != "eu" {
		t.Fatal("bad env")
	}
	if sid, id, ok := p.signer.Verify(got["REGISTRY_TOKEN"]); !ok || sid != input.SessionID || id != p.Services["registry"].ID {
		t.Fatal("bad signature")
	}
	for _, override := range []EnvironmentInput{{Env: map[string]string{"REGISTRY": "other"}}, {EnvFrom: []string{"WORKER_TOKEN"}}, {EnvFrom: []string{"BROKER_SIGNING_KEY"}}} {
		if _, err := p.ResolveEnvironment(input, override, []string{"WORKER_TOKEN", "BROKER_SIGNING_KEY"}); err == nil {
			t.Fatal("allowed override or exposed credential")
		}
	}
}
