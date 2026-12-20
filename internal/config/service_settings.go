package config

import (
	"encoding/json"
	"strings"

	"github.com/google/uuid"
)

type Service struct {
	ID          uuid.UUID              `json:"id"`
	Code        string                 `json:"code"`
	Name        string                 `json:"name"`
	Description string                 `json:"description"`
	Endpoint    string                 `json:"endpoint"`
	Delivery    string                 `json:"delivery"`
	Broker      *BrokerConfig          `json:"broker"`
	Environment map[string]DirectValue `json:"environment"`
	Credentials map[string]string      `json:"credentials"`
}

func (v DirectValue) MarshalJSON() ([]byte, error) {
	if v.Literal != nil {
		return json.Marshal(*v.Literal)
	}
	return json.Marshal(map[string]string{"from": v.From})
}
func (v *DirectValue) UnmarshalJSON(raw []byte) error {
	var literal string
	if len(raw) > 0 && raw[0] == '"' && json.Unmarshal(raw, &literal) == nil {
		*v = DirectValue{Literal: &literal}
		return nil
	}
	var ref map[string]string
	if err := json.Unmarshal(raw, &ref); err != nil || len(ref) != 1 || ref["from"] == "" {
		return invalid("Invalid environment assignment.", "environment")
	}
	*v = DirectValue{From: ref["from"]}
	return nil
}

func (s Service) Validate() error {
	if !serviceCode.MatchString(s.Code) {
		return invalid("Invalid service code.", "code")
	}
	for field, v := range map[string]string{"name": s.Name, "description": s.Description} {
		if strings.TrimSpace(v) == "" || strings.ContainsRune(v, 0) {
			return invalid("A nonblank value is required.", field)
		}
	}
	if !validEndpoint(s.Endpoint) {
		return invalid("Invalid HTTP(S) endpoint.", "endpoint")
	}
	if len(s.Environment) == 0 {
		return invalid("Provide environment assignments.", "environment")
	}
	for name, v := range s.Environment {
		if !validEnvName(name) || (v.Literal != nil && strings.ContainsRune(*v.Literal, 0)) || (v.Literal == nil && v.From != "endpoint" && v.From != "endpoint.host") {
			return invalid("Invalid environment assignment.", "environment", name)
		}
	}
	for field, name := range s.Credentials {
		if strings.TrimSpace(field) == "" || strings.ContainsRune(field, 0) || !validEnvName(name) {
			return invalid("Invalid credential assignment.", "credentials", field)
		}
	}
	if !s.validBroker() {
		return invalid("Invalid delivery, authentication or credential assignments.", "broker")
	}
	return nil
}
