package helper

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
)

// Kimi requests carry tool_choice and response_format through every relay
// format. Some upstreams answer malformed values with an empty 200 body, which
// the client otherwise sees as an opaque 500. Validation here runs before
// channel selection, so the same rule applies on Chat, Messages and Responses.

// kimiThinkingConflictMessage is the upstream's own 400 text for forcing a
// function on a model that always thinks.
const kimiThinkingConflictMessage = "tool_choice 'specified' is incompatible with thinking enabled"

// isKimiAlwaysThinkingModel reports K3 models, which always think and reject
// a forced function tool_choice upstream.
func isKimiAlwaysThinkingModel(model string) bool {
	return strings.HasPrefix(strings.ToLower(model), "kimi-k3")
}

// kimiThinkingExplicitlyDisabled reports whether a Chat thinking object sets
// type "disabled". An omitted or null thinking field, or any other type, counts
// as thinking enabled.
func kimiThinkingExplicitlyDisabled(raw json.RawMessage) bool {
	if len(raw) == 0 || string(raw) == "null" {
		return false
	}
	var thinking struct {
		Type string `json:"type"`
	}
	if err := common.Unmarshal(raw, &thinking); err != nil {
		return false
	}
	return thinking.Type == "disabled"
}

// kimiResponsesThinkingDisabled reports whether a Responses request turns
// thinking off with reasoning.effort "none".
func kimiResponsesThinkingDisabled(reasoning *dto.Reasoning) bool {
	return reasoning != nil && reasoning.Effort == "none"
}

// validateKimiToolChoice accepts the Chat Completions and Responses shapes:
// a string keyword, or {"type":"function", "function":{"name":...}} (Chat) /
// {"type":"function","name":...} (Responses). A forced function on K3 is
// rejected unless the request explicitly disables thinking; the upstream then
// decides whether it accepts the combination.
func validateKimiToolChoice(model string, thinkingDisabled bool, raw json.RawMessage) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var keyword string
	if err := common.Unmarshal(raw, &keyword); err == nil {
		if !slices.Contains([]string{"auto", "none", "required"}, keyword) {
			return errors.New("tool_choice must be auto, none, required or a function object")
		}
		return nil
	}
	var object map[string]json.RawMessage
	if err := common.Unmarshal(raw, &object); err != nil {
		return errors.New("tool_choice must be a string or an object")
	}
	var choiceType string
	if err := common.Unmarshal(object["type"], &choiceType); err != nil || choiceType != "function" {
		return errors.New("tool_choice.type must be function")
	}
	name, err := functionNameFromToolChoice(object)
	if err != nil {
		return err
	}
	if strings.TrimSpace(name) == "" {
		return errors.New("tool_choice.function.name is required")
	}
	if isKimiAlwaysThinkingModel(model) && !thinkingDisabled {
		return errors.New(kimiThinkingConflictMessage)
	}
	return nil
}

// functionNameFromToolChoice reads the name from either the Chat nested form
// or the Responses flat form.
func functionNameFromToolChoice(object map[string]json.RawMessage) (string, error) {
	source := object
	if nested, ok := object["function"]; ok {
		var function map[string]json.RawMessage
		if err := common.Unmarshal(nested, &function); err != nil {
			return "", errors.New("tool_choice.function must be an object")
		}
		source = function
	}
	var name string
	if raw, ok := source["name"]; ok {
		if err := common.Unmarshal(raw, &name); err != nil {
			return "", fmt.Errorf("tool_choice name must be a string")
		}
	}
	return name, nil
}

// validateKimiMessagesToolChoice accepts the Anthropic Messages shape:
// {"type":"auto"|"any"|"none"} or {"type":"tool","name":...}.
func validateKimiMessagesToolChoice(model string, thinkingDisabled bool, raw json.RawMessage) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var object struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if err := common.Unmarshal(raw, &object); err != nil {
		return errors.New("tool_choice must be an object")
	}
	switch object.Type {
	case "auto", "any", "none":
		return nil
	case "tool":
		if strings.TrimSpace(object.Name) == "" {
			return errors.New("tool_choice.name is required when type is tool")
		}
		if isKimiAlwaysThinkingModel(model) && !thinkingDisabled {
			return errors.New(kimiThinkingConflictMessage)
		}
		return nil
	default:
		return errors.New("tool_choice.type must be auto, any, none or tool")
	}
}

// validateKimiResponseFormat accepts the Chat Completions response_format
// object. json_schema requires a schema body. Schema internals are left to the
// upstream, matching the reported contract.
func validateKimiResponseFormat(raw json.RawMessage) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var format struct {
		Type       string          `json:"type"`
		JsonSchema json.RawMessage `json:"json_schema"`
	}
	if err := common.Unmarshal(raw, &format); err != nil {
		return errors.New("response_format must be an object")
	}
	switch format.Type {
	case "text", "json_object":
		return nil
	case "json_schema":
		if len(format.JsonSchema) == 0 || string(format.JsonSchema) == "null" {
			return errors.New("json_schema is required when type is json_schema")
		}
		return nil
	default:
		return errors.New("response_format.type must be text, json_object or json_schema")
	}
}

// validateKimiChatFieldsFromBody checks the Chat-only fields. It reads them as
// raw JSON because the DTO keeps tool_choice as any.
func validateKimiChatFieldsFromBody(c *gin.Context, model string) error {
	if !isKimiModel(model) {
		return nil
	}
	var fields struct {
		ToolChoice     json.RawMessage `json:"tool_choice"`
		ResponseFormat json.RawMessage `json:"response_format"`
		Thinking       json.RawMessage `json:"thinking"`
	}
	if err := common.UnmarshalBodyReusable(c, &fields); err != nil {
		return err
	}
	thinkingDisabled := kimiThinkingExplicitlyDisabled(fields.Thinking)
	if err := validateKimiToolChoice(model, thinkingDisabled, fields.ToolChoice); err != nil {
		return err
	}
	return validateKimiResponseFormat(fields.ResponseFormat)
}
