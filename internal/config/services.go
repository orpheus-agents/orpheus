package config

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

var serviceCode = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)

func ValidServiceCode(code string) bool { return serviceCode.MatchString(code) }

type DirectValue struct {
	Literal *string
	From    string
}

func validEnvName(name string) bool {
	return envName.MatchString(name) && !slices.Contains(reserved, name)
}

func validEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		return err == nil && n >= 1 && n <= 65535
	}
	return !strings.HasSuffix(u.Host, ":")
}

func (s Service) EnvNames() []string {
	names := slices.Collect(maps.Keys(s.Environment))
	for _, c := range s.Credentials {
		names = append(names, c)
	}
	slices.Sort(names)
	return slices.Compact(names)
}

type ServiceIDs map[string]uuid.UUID

func (ids ServiceIDs) ValidateServiceCodes(codes []string, prefix ...any) ([]string, error) {
	seen := make(map[string]bool, len(codes))
	for i, code := range codes {
		path := append(slices.Clone(prefix), "services", i)
		if !serviceCode.MatchString(code) || seen[code] {
			return nil, invalid("Service codes must be valid and unique.", path...)
		}
		seen[code] = true
		if _, ok := ids[code]; !ok {
			problem := invalid(fmt.Sprintf("Unknown service %q.", code), path...)
			problem.Problem.Code = "unknown_service"
			return nil, problem
		}
	}
	out := append([]string{}, codes...)
	slices.Sort(out)
	return out, nil
}

type EnvironmentInput struct {
	SessionID uuid.UUID
	Services  []string
	EnvFrom   []string
	Env       map[string]string
}

// EnvironmentService holds the current settings and lazily decrypts direct
// credentials only when a process needs them.
type EnvironmentService struct {
	Service
	DirectValues func() (map[string]string, error)
}

// ResolveEnvironment resolves the run first so shadowed session assignments
// need neither an environment lookup nor decryption.
func (p Deployment) ResolveEnvironment(base, override EnvironmentInput, services map[string]EnvironmentService, allowed []string) (map[string]string, error) {
	override.SessionID = base.SessionID
	overrides, err := p.resolveLevel(override, nil, services, allowed)
	if err != nil {
		return nil, err
	}
	out, err := p.resolveLevel(base, overrides, services, allowed)
	if err != nil {
		return nil, err
	}
	maps.Copy(out, overrides)
	return out, nil
}

func (p Deployment) resolveLevel(in EnvironmentInput, shadow map[string]string, services map[string]EnvironmentService, allowed []string) (map[string]string, error) {
	out := make(map[string]string)
	owners := make(map[string]string)
	assign := func(name, value, owner string) error {
		if _, ok := shadow[name]; ok {
			return nil
		}
		if prev, ok := out[name]; ok && prev != value {
			return fmt.Errorf("environment variable %q has conflicting assignments from %s and %s", name, owners[name], owner)
		}
		out[name], owners[name] = value, owner
		return nil
	}

	if err := validateEnvironment(in.Env, in.EnvFrom, nil); err != nil {
		return nil, errors.New("invalid explicit environment configuration")
	}
	for name, value := range in.Env {
		if err := assign(name, value, "explicit env"); err != nil {
			return nil, err
		}
	}
	for _, ref := range in.EnvFrom {
		if _, ok := shadow[ref]; ok {
			continue
		}
		if !slices.Contains(allowed, ref) {
			return nil, fmt.Errorf("explicit env_from: worker ENV %q is not allowed", ref)
		}
		value, ok := os.LookupEnv(ref)
		if !ok {
			return nil, fmt.Errorf("explicit env_from: worker ENV %q is unavailable", ref)
		}
		if err := assign(ref, value, "explicit env_from"); err != nil {
			return nil, err
		}
	}
	for _, code := range in.Services {
		s, ok := services[code]
		if !ok {
			return nil, fmt.Errorf("selected service %q is unavailable", code)
		}
		var signed string
		if s.Broker != nil {
			if p.signer == nil || p.origin == nil || in.SessionID == uuid.Nil {
				return nil, fmt.Errorf("broker not configured for %q", code)
			}
			u, err := url.Parse(s.Endpoint)
			if err != nil {
				return nil, fmt.Errorf("invalid endpoint for %q", code)
			}
			u.Scheme, u.Host = p.origin.Scheme, p.origin.Host
			s.Endpoint = u.String()
			signed = p.signer.Sign(in.SessionID, s.ID)
		}
		for name, v := range s.Environment {
			var value string
			switch {
			case v.Literal != nil:
				value = *v.Literal
			case v.From == "endpoint":
				value = s.Endpoint
			default: // endpoint.host, validated on load.
				u, err := url.Parse(s.Endpoint)
				if err != nil {
					return nil, fmt.Errorf("invalid endpoint in service %q", code)
				}
				value = u.Host
			}
			if other, ok := shadow[name]; ok && s.Broker != nil && v.From != "" && other != value {
				for field, c := range s.Credentials {
					if s.Broker.Auth == "basic" && field == "username" {
						continue
					}
					if replacement, replaced := shadow[c]; !replaced || replacement == signed {
						return nil, fmt.Errorf("cannot override broker endpoint %q for %q", name, code)
					}
				}
			}
			if err := assign(name, value, "service "+code+".environment"); err != nil {
				return nil, err
			}
		}
		for _, field := range slices.Sorted(maps.Keys(s.Credentials)) {
			c := s.Credentials[field]
			if _, ok := shadow[c]; ok {
				continue
			}
			var val string
			if s.Broker != nil {
				val = signed
				if s.Broker.Auth == "basic" && field == "username" {
					val = "broker"
				}
			} else {
				if s.DirectValues == nil {
					return nil, errors.New("service credentials unavailable")
				}
				values, err := s.DirectValues()
				if err != nil || values[field] == "" {
					return nil, errors.New("service credentials unavailable")
				}
				val = values[field]
			}
			if err := assign(c, val, "service "+code+".credentials."+field); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}
