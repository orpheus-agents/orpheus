package config

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus/internal/broker/token"
	"github.com/orpheus-agents/orpheus/internal/secret"
	"golang.org/x/net/http/httpguts"
)

type BrokerConfig struct {
	Auth   string  `toml:"auth" json:"auth"`
	Header *string `toml:"header" json:"header,omitempty"`
}

// RFC 6750 section 2.1 and RFC 7617 section 2.
var bearerToken = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)

// Validate the exact bytes that the upstream receives. Basic encodes both
// fields together and uses the first colon to separate them.
func (b *BrokerConfig) ValidCredential(field, value string) bool {
	if b == nil {
		return true
	}
	if b.Auth == "basic" {
		return (field != "username" || !strings.Contains(value, ":")) && !strings.ContainsFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f })
	}
	if b.Auth == "bearer" {
		return bearerToken.MatchString(value)
	}
	return httpguts.ValidHeaderFieldValue(value) && strings.Trim(value, " \t") == value
}

func validAuthHeader(name string) bool {
	name = http.CanonicalHeaderKey(name)
	switch name {
	case "Authorization", "Host", "Content-Length", "Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade", "Forwarded", "Cookie", "Set-Cookie", "Via", "Expect", "Content-Type", "Content-Encoding", "User-Agent", "Accept-Encoding":
		return false
	}
	return httpguts.ValidHeaderFieldName(name) && !strings.HasPrefix(name, "X-Forwarded-")
}

func (s Service) validBroker() bool {
	if s.Delivery == "direct" {
		return s.Broker == nil
	}
	if s.Delivery != "broker" || s.Broker == nil {
		return false
	}
	endpoint := false
	for _, v := range s.Environment {
		endpoint = endpoint || v.From != ""
	}
	if !endpoint {
		return false
	}
	switch s.Broker.Auth {
	case "header":
		return s.Broker.Header != nil && validAuthHeader(*s.Broker.Header) && len(s.Credentials) == 1
	case "bearer":
		return s.Broker.Header == nil && len(s.Credentials) == 1
	case "basic":
		u, uok := s.Credentials["username"]
		p, pok := s.Credentials["password"]
		return s.Broker.Header == nil && len(s.Credentials) == 2 && uok && pok && u != p
	}
	return false
}

func (p *Deployment) indexServices() error {
	p.ServiceCodeByID = make(map[uuid.UUID]string)
	p.brokerSources = make(map[string]bool)
	for code, s := range p.Services {
		if s.ID == uuid.Nil || p.ServiceCodeByID[s.ID] != "" {
			return fmt.Errorf("service %q requires a unique nonzero UUID", code)
		}
		p.ServiceCodeByID[s.ID] = code
		if s.Broker != nil {
			for _, c := range p.FileSources[code] {
				p.brokerSources[c] = true
			}
		}
	}
	for code, s := range p.Services {
		if s.Broker != nil {
			continue
		}
		for _, c := range p.FileSources[code] {
			if p.brokerSources[c] {
				return fmt.Errorf("direct service %q uses a broker credential", code)
			}
		}
	}
	return nil
}

func (p *Deployment) setupWorker() error {
	if len(p.brokerSources) == 0 && os.Getenv("BROKER_PUBLIC_URL") == "" && os.Getenv("BROKER_SIGNING_KEY") == "" {
		return nil
	}
	origin := os.Getenv("BROKER_PUBLIC_URL")
	u, err := url.Parse(origin)
	if err != nil || !validEndpoint(origin) || u.Scheme != "https" || u.Path != "" {
		return errors.New("BROKER_PUBLIC_URL must be an HTTPS origin without a path")
	}
	p.origin = u
	p.signer, err = token.ParseKey(os.Getenv("BROKER_SIGNING_KEY"))
	return err
}

func BrokerCipher() (*secret.Cipher, error) {
	raw := os.Getenv("BROKER_ENCRYPTION_KEY")
	if raw == "" {
		return nil, nil
	}
	c, err := secret.New(raw)
	if err != nil {
		return nil, fmt.Errorf("BROKER_ENCRYPTION_KEY: %w", err)
	}
	return c, nil
}
