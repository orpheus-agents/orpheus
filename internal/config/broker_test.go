package config

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestBrokerConfiguration(t *testing.T) {
	basic := registryService()
	basic.Delivery = "broker"
	basic.Broker = &BrokerConfig{Auth: "basic"}
	if err := basic.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*Service){
		func(s *Service) { s.Broker = &BrokerConfig{Auth: "bearer"} },
		func(s *Service) { s.Broker = &BrokerConfig{Auth: "basic", Header: new("X-Custom")} },
		func(s *Service) { s.Credentials = map[string]string{"key": "TOKEN"} },
		func(s *Service) { s.Environment = map[string]DirectValue{"X": {Literal: new("literal")}} },
		func(s *Service) { s.Delivery = "direct" },
	} {
		s := basic
		change(&s)
		if s.Validate() == nil {
			t.Fatal("invalid broker accepted")
		}
	}
	single := basic
	single.Credentials = map[string]string{"key": "TOKEN"}
	for _, header := range []string{"", "host", "X-Forwarded-Host", "Connection", "a:b", "AUthorization", "Transfer-Encoding", "invalid name"} {
		single.Broker = &BrokerConfig{Auth: "header", Header: &header}
		if single.Validate() == nil {
			t.Fatal(header)
		}
	}
	for _, auth := range []*BrokerConfig{{Auth: "bearer"}, {Auth: "header", Header: new("X-Test")}} {
		single.Broker = auth
		if err := single.Validate(); err != nil {
			t.Fatal(err)
		}
	}
	p := Deployment{}
	services := map[string]EnvironmentService{"registry": {Service: basic}}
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
	got, err := p.ResolveEnvironment(input, EnvironmentInput{}, services, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got["REGISTRY_USER"] != "broker" || got["URL"] != "https://broker.example:9443/path/v1" || got["REGISTRY"] != "broker.example:9443" || got["REGION"] != "eu" {
		t.Fatal("bad env")
	}
	if sid, id, ok := p.signer.Verify(got["REGISTRY_TOKEN"]); !ok || sid != input.SessionID || id != basic.ID {
		t.Fatal("bad signature")
	}
	for _, override := range []EnvironmentInput{{Env: map[string]string{"REGISTRY": "other"}}, {EnvFrom: []string{"BROKER_ENCRYPTION_KEY"}}, {EnvFrom: []string{"BROKER_SIGNING_KEY"}}} {
		if _, err := p.ResolveEnvironment(input, override, services, []string{"BROKER_ENCRYPTION_KEY", "BROKER_SIGNING_KEY"}); err == nil {
			t.Fatal("allowed override or exposed credential")
		}
	}
}

func TestBrokerDelivery(t *testing.T) {
	t.Setenv("BROKER_SIGNING_KEY", base64.URLEncoding.EncodeToString(make([]byte, 32)))
	t.Setenv("BROKER_PUBLIC_URL", "https://broker.example")
	p := Deployment{}
	if err := p.setupWorker(); err != nil {
		t.Fatal(err)
	}
	services := map[string]EnvironmentService{"db": {Service: Service{ID: uuid.New(), Endpoint: "https://upstream.example/path", Delivery: "broker", Broker: &BrokerConfig{Auth: "bearer"}, Environment: map[string]DirectValue{"URL": {From: "endpoint"}}, Credentials: map[string]string{"key": "TOKEN"}}}}
	env, err := p.ResolveEnvironment(EnvironmentInput{SessionID: uuid.New(), Services: []string{"db"}}, EnvironmentInput{}, services, nil)
	if err != nil || env["URL"] != "https://broker.example/path" || env["TOKEN"] == "" {
		t.Fatal("broker missing", err)
	}
	t.Setenv("BROKER_ENCRYPTION_KEY", "invalid-key-material")
	if _, err := BrokerCipher(); err == nil || !strings.Contains(err.Error(), "BROKER_ENCRYPTION_KEY") || strings.Contains(err.Error(), "invalid-key-material") {
		t.Fatal("invalid diagnostic")
	}
	if validEnvName("BROKER_ENCRYPTION_KEY") {
		t.Fatal("broker encryption key exposed")
	}
}
