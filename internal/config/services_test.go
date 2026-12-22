package config

import (
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus/internal/session"
)

func registryService() Service {
	return Service{
		ID: uuid.New(), Code: "registry", Name: "Registry", Description: "Image registry",
		Delivery: "direct", Endpoint: "https://registry.example:5443/path/v1",
		Credentials: map[string]string{"password": "REGISTRY_TOKEN", "username": "REGISTRY_USER"},
		Environment: map[string]DirectValue{
			"REGISTRY": {From: "endpoint.host"},
			"URL":      {From: "endpoint"},
			"REGION":   {Literal: new("eu")},
			"EMPTY":    {Literal: new("")},
		},
	}
}

func TestServiceConfiguration(t *testing.T) {
	s := registryService()
	if err := s.Validate(); err != nil || !slices.Equal(s.EnvNames(), []string{"EMPTY", "REGION", "REGISTRY", "REGISTRY_TOKEN", "REGISTRY_USER", "URL"}) {
		t.Fatal(s, err)
	}
	for _, endpoint := range []string{"relative/path", "https://:5443", "https://registry.example:70000", "https://registry.example:x", "https://user@registry.example", "https://registry.example/path?", "https://registry.example/path#", "ftp://registry.example"} {
		s.Endpoint = endpoint
		if s.Validate() == nil {
			t.Fatal(endpoint)
		}
	}
	for _, change := range []func(*Service){
		func(s *Service) { s.Code = "Bad" },
		func(s *Service) { s.Code = strings.Repeat("a", 65) },
		func(s *Service) { s.Name = " " },
		func(s *Service) { s.Description = " " },
		func(s *Service) { s.Delivery = "broker" },
		func(s *Service) { s.Credentials["key"] = "BAD-NAME" },
		func(s *Service) { s.Credentials["key"] = "" },
		func(s *Service) { s.Environment["URL"] = DirectValue{From: "auth.key"} },
		func(s *Service) { s.Environment["EMPTY"] = DirectValue{Literal: new("\x00")} },
		func(s *Service) { s.Environment["ORPHEUS_RUN_ID"] = DirectValue{From: "endpoint"} },
		func(s *Service) { s.Environment = nil },
	} {
		s = registryService()
		change(&s)
		if s.Validate() == nil {
			t.Fatal("accepted invalid service", s)
		}
	}
}

func TestValidateServiceCodes(t *testing.T) {
	p := ServiceIDs{"a": uuid.New(), "b": uuid.New()}
	input := []string{"b", "a"}
	got, err := p.ValidateServiceCodes(input)
	if err != nil || !slices.Equal(got, []string{"a", "b"}) || input[0] != "b" {
		t.Fatal(got, err)
	}
	if got, err := p.ValidateServiceCodes(nil); err != nil || got == nil || len(got) != 0 {
		t.Fatal(got, err)
	}
	for _, tc := range []struct {
		codes []string
		code  string
		index int
	}{
		{[]string{"a", "missing"}, "unknown_service", 1}, {[]string{"a", "a"}, "validation_error", 1}, {[]string{"BAD"}, "validation_error", 0},
	} {
		_, err := p.ValidateServiceCodes(tc.codes, "configuration", "sandbox")
		problem, ok := errors.AsType[*session.APIError](err)
		if !ok || problem.Problem.Code != tc.code || !reflect.DeepEqual(problem.Problem.Details[0].Path, []any{"body", "configuration", "sandbox", "services", tc.index}) {
			t.Fatal(tc, err)
		}
	}
}

func TestResolveDirectEnvironment(t *testing.T) {
	p := Deployment{}
	values := map[string]string{"username": "reader", "password": "first-value"}
	services := map[string]EnvironmentService{"registry": {Service: registryService(), DirectValues: func() (map[string]string, error) { return values, nil }}}
	allowed := []string{"REGISTRY_USER"}
	base := EnvironmentInput{Services: []string{"registry"}, Env: map[string]string{"REGION": "eu"}, EnvFrom: []string{"REGISTRY_USER"}}
	t.Setenv("REGISTRY_USER", "reader")
	t.Setenv("REGISTRY_TOKEN", "not-a-service-secret")
	want := map[string]string{"URL": "https://registry.example:5443/path/v1", "REGISTRY": "registry.example:5443", "REGION": "eu", "REGISTRY_USER": "reader", "REGISTRY_TOKEN": "first-value", "EMPTY": ""}
	got, err := p.ResolveEnvironment(base, EnvironmentInput{}, services, allowed)
	if err != nil || !maps.Equal(got, want) {
		t.Fatal(got, err)
	}
	values["password"] = "rotated-value"
	base.Env["REGISTRY_TOKEN"] = "disallowed-literal-value"
	_, err = p.ResolveEnvironment(base, EnvironmentInput{}, services, allowed)
	if err == nil || !strings.Contains(err.Error(), "REGISTRY_TOKEN") || !strings.Contains(err.Error(), "registry.credentials.password") || strings.Contains(err.Error(), "value") {
		t.Fatal(err)
	}
	delete(base.Env, "REGISTRY_TOKEN")
	got, err = p.ResolveEnvironment(base, EnvironmentInput{}, services, allowed)
	if err != nil || got["REGISTRY_TOKEN"] != "rotated-value" {
		t.Fatal(got, err)
	}
	values["password"] = ""
	if _, err := p.ResolveEnvironment(base, EnvironmentInput{}, services, allowed); err == nil || !strings.Contains(err.Error(), "credentials unavailable") {
		t.Fatal(err)
	}
	override := EnvironmentInput{Env: map[string]string{"REGISTRY_TOKEN": "run-value"}}
	got, err = p.ResolveEnvironment(base, override, services, allowed)
	if err != nil || got["REGISTRY_TOKEN"] != "run-value" {
		t.Fatal(got, err)
	}
	for _, name := range []string{"REGISTRY_TOKEN", "REGION"} {
		if _, err := p.ResolveEnvironment(EnvironmentInput{EnvFrom: []string{name}}, EnvironmentInput{}, nil, nil); err == nil {
			t.Fatalf("allowed direct source %s", name)
		}
	}
	t.Setenv("WORKER_TOKEN", "")
	got, err = p.ResolveEnvironment(EnvironmentInput{EnvFrom: []string{"WORKER_TOKEN"}}, EnvironmentInput{}, nil, []string{"WORKER_TOKEN"})
	if err != nil || !maps.Equal(got, map[string]string{"WORKER_TOKEN": ""}) {
		t.Fatal(got, err)
	}
	base.EnvFrom = nil
	delete(services, "registry")
	if _, err := p.ResolveEnvironment(base, override, services, allowed); err == nil || !strings.Contains(err.Error(), "registry") {
		t.Fatal(err)
	}
}
