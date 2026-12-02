package helper

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestValidateKimiToolChoice(t *testing.T) {
	tests := []struct {
		name    string
		model   string
		raw     string
		wantErr string
	}{
		{name: "absent", model: "kimi-k3.1-pro", raw: ``},
		{name: "null", model: "kimi-k3.1-pro", raw: `null`},
		{name: "auto", model: "kimi-k3.1-pro", raw: `"auto"`},
		{name: "none", model: "kimi-k3.1-pro", raw: `"none"`},
		{name: "required", model: "kimi-k3.1-pro", raw: `"required"`},
		{name: "forced function on non-K3 Kimi", model: "kimi-k2.6", raw: `{"type":"function","function":{"name":"get_weather"}}`},
		{name: "invalid keyword", model: "kimi-k3.1-pro", raw: `"bogus"`, wantErr: "tool_choice must be auto, none, required or a function object"},
		{name: "integer", model: "kimi-k3.1-pro", raw: `3`, wantErr: "tool_choice must be a string or an object"},
		{name: "unsupported object type", model: "kimi-k3.1-pro", raw: `{"type":"bogus"}`, wantErr: "tool_choice.type must be function"},
		{name: "function without name", model: "kimi-k3.1-pro", raw: `{"type":"function","function":{}}`, wantErr: "tool_choice.function.name is required"},
		{name: "function with blank name", model: "kimi-k3.1-pro", raw: `{"type":"function","name":"  "}`, wantErr: "tool_choice.function.name is required"},
		{name: "chat forced function on K3", model: "kimi-k3.1-pro", raw: `{"type":"function","function":{"name":"get_weather"}}`, wantErr: kimiThinkingConflictMessage},
		{name: "responses forced function on K3", model: "kimi-k3", raw: `{"type":"function","name":"get_weather"}`, wantErr: kimiThinkingConflictMessage},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateKimiToolChoice(tt.model, false, json.RawMessage(tt.raw))
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.EqualError(t, err, tt.wantErr)
		})
	}
}

func TestValidateKimiMessagesToolChoice(t *testing.T) {
	tests := []struct {
		name    string
		model   string
		raw     string
		wantErr string
	}{
		{name: "absent", model: "kimi-k3.1-pro", raw: ``},
		{name: "auto", model: "kimi-k3.1-pro", raw: `{"type":"auto"}`},
		{name: "any", model: "kimi-k3.1-pro", raw: `{"type":"any"}`},
		{name: "unknown type", model: "kimi-k3.1-pro", raw: `{"type":"bogus"}`, wantErr: "tool_choice.type must be auto, any, none or tool"},
		{name: "tool without name", model: "kimi-k3.1-pro", raw: `{"type":"tool"}`, wantErr: "tool_choice.name is required when type is tool"},
		{name: "named tool on K3", model: "kimi-k3.1-pro", raw: `{"type":"tool","name":"get_weather"}`, wantErr: kimiThinkingConflictMessage},
		{name: "named tool on non-K3 Kimi", model: "kimi-k2.6", raw: `{"type":"tool","name":"get_weather"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateKimiMessagesToolChoice(tt.model, false, json.RawMessage(tt.raw))
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.EqualError(t, err, tt.wantErr)
		})
	}
}

// Thinking is on unless the request explicitly disables it. A forced function
// on a K3 model is rejected while thinking is on, and passed through when
// thinking is explicitly disabled.
func TestKimiForcedToolChoiceThinkingBoundary(t *testing.T) {
	forced := json.RawMessage(`{"type":"function","function":{"name":"get_weather"}}`)
	tests := []struct {
		name     string
		model    string
		disabled bool
		wantErr  bool
	}{
		{name: "thinking omitted on K3 is rejected", model: "kimi-k3.1-pro", disabled: false, wantErr: true},
		{name: "thinking enabled on K3 is rejected", model: "kimi-k3", disabled: false, wantErr: true},
		{name: "thinking disabled on K3 passes to upstream", model: "kimi-k3.1-pro", disabled: true, wantErr: false},
		{name: "non-K3 Kimi is not restricted", model: "kimi-k2.6", disabled: false, wantErr: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateKimiToolChoice(tt.model, tt.disabled, forced)
			if tt.wantErr {
				assert.EqualError(t, err, kimiThinkingConflictMessage)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestKimiThinkingExplicitlyDisabled(t *testing.T) {
	assert.True(t, kimiThinkingExplicitlyDisabled(json.RawMessage(`{"type":"disabled"}`)))
	assert.False(t, kimiThinkingExplicitlyDisabled(json.RawMessage(`{"type":"enabled"}`)))
	assert.False(t, kimiThinkingExplicitlyDisabled(json.RawMessage(`{}`)))
	assert.False(t, kimiThinkingExplicitlyDisabled(json.RawMessage(`null`)))
	assert.False(t, kimiThinkingExplicitlyDisabled(nil))
}

func TestValidateKimiResponseFormat(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		wantErr string
	}{
		{name: "absent", raw: ``},
		{name: "text", raw: `{"type":"text"}`},
		{name: "json_object", raw: `{"type":"json_object"}`},
		{name: "json_schema with body", raw: `{"type":"json_schema","json_schema":{"name":"b","schema":{"type":"object"}}}`},
		{name: "json_schema without body", raw: `{"type":"json_schema"}`, wantErr: "json_schema is required when type is json_schema"},
		{name: "unknown type", raw: `{"type":"bogus"}`, wantErr: "response_format.type must be text, json_object or json_schema"},
		{name: "missing type", raw: `{}`, wantErr: "response_format.type must be text, json_object or json_schema"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateKimiResponseFormat(json.RawMessage(tt.raw))
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.EqualError(t, err, tt.wantErr)
		})
	}
}
