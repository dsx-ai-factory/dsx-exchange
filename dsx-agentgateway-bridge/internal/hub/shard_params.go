// Copyright 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/NVIDIA/dsx-exchange/dsx-agentgateway-bridge/internal/config"
	bridgemcp "github.com/NVIDIA/dsx-exchange/dsx-agentgateway-bridge/internal/mcp"
)

const ShardIDArgument = "shard_id"

func callArgumentsMap(raw any) (map[string]any, error) {
	if raw == nil {
		return map[string]any{}, nil
	}
	var args map[string]any
	if err := bridgemcp.DecodeParams(raw, &args); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if args == nil {
		return map[string]any{}, nil
	}
	return args, nil
}

func consumeShardID(args map[string]any) (string, error) {
	raw, ok := args[ShardIDArgument]
	if !ok {
		return "", errors.New("missing shard_id")
	}
	shardID, ok := raw.(string)
	if !ok {
		return "", errors.New("shard_id must be a string")
	}
	if !config.ValidShardID(shardID) {
		return "", fmt.Errorf("invalid shard_id %q", shardID)
	}
	delete(args, ShardIDArgument)
	return shardID, nil
}

func consumeShardIDFromStrings(args map[string]string) (string, error) {
	shardID, ok := args[ShardIDArgument]
	if !ok {
		return "", errors.New("missing shard_id")
	}
	if !config.ValidShardID(shardID) {
		return "", fmt.Errorf("invalid shard_id %q", shardID)
	}
	delete(args, ShardIDArgument)
	return shardID, nil
}

func parsePromptGetParams(raw any) (mcp.GetPromptParams, error) {
	var params mcp.GetPromptParams
	if raw == nil {
		return params, errors.New("missing params")
	}
	if err := bridgemcp.DecodeParams(raw, &params); err != nil {
		return params, fmt.Errorf("invalid params: %w", err)
	}
	if params.Name == "" {
		return params, errors.New("missing prompt name")
	}
	if params.Arguments == nil {
		params.Arguments = map[string]string{}
	}
	return params, nil
}

func parseCompletionParams(raw any) (mcp.CompleteParams, error) {
	var params mcp.CompleteParams
	if raw == nil {
		return params, errors.New("missing params")
	}
	if err := bridgemcp.DecodeParams(raw, &params); err != nil {
		return params, fmt.Errorf("invalid params: %w", err)
	}
	if params.Context.Arguments == nil {
		params.Context.Arguments = map[string]string{}
	}
	return params, nil
}

func nilIfEmpty[V any](values map[string]V) map[string]V {
	if len(values) == 0 {
		return nil
	}
	return values
}

// toolsWithShardID edits leaf tools as JSON objects. Decoding a tool into
// mcp.Tool drops JSON Schema keywords that mcp.ToolArgumentsSchema does not
// model, for example anyOf and $schema, and renames definitions to $defs.
func toolsWithShardID(tools []json.RawMessage) []json.RawMessage {
	out := make([]json.RawMessage, 0, len(tools))
	for _, tool := range tools {
		augmented, err := toolWithShardID(tool)
		if err != nil {
			continue
		}
		out = append(out, augmented)
	}
	return out
}

// toolWithShardID changes only inputSchema. The hub keeps all other tool
// members and schema keywords as the leaf sent them.
func toolWithShardID(raw json.RawMessage) (json.RawMessage, error) {
	var tool map[string]json.RawMessage
	if err := json.Unmarshal(raw, &tool); err != nil {
		return nil, err
	}
	if tool == nil {
		return nil, errors.New("tool must be a JSON object")
	}
	// A pointer separates JSON null from a string. A missing name makes
	// json.Unmarshal fail because the raw value is empty.
	var name *string
	if err := json.Unmarshal(tool["name"], &name); err != nil {
		return nil, fmt.Errorf("invalid tool name: %w", err)
	}
	if name == nil {
		return nil, errors.New("tool name must be a string")
	}
	if *name == BridgeListShardsToolName {
		return nil, fmt.Errorf("tool name %q is reserved by the hub", *name)
	}
	schema, err := inputSchemaWithShardID(tool["inputSchema"])
	if err != nil {
		return nil, err
	}
	tool["inputSchema"] = schema
	return json.Marshal(tool)
}

// inputSchemaWithShardID decodes schema members as raw JSON, so values such as
// integers above 2^53 keep their exact text.
func inputSchemaWithShardID(raw json.RawMessage) (json.RawMessage, error) {
	var schema map[string]json.RawMessage
	if err := decodeOptional(raw, &schema); err != nil {
		return nil, err
	}
	if schema == nil {
		schema = map[string]json.RawMessage{}
	}
	var properties map[string]json.RawMessage
	if err := decodeOptional(schema["properties"], &properties); err != nil {
		return nil, err
	}
	// shard_id is reserved for hub routing. If a leaf already uses that name,
	// skip the tool rather than expose an ambiguous invocation contract.
	if _, ok := properties[ShardIDArgument]; ok {
		return nil, fmt.Errorf("input schema already defines %s", ShardIDArgument)
	}
	if properties == nil {
		properties = map[string]json.RawMessage{}
	}
	property, err := json.Marshal(shardIDSchemaProperty())
	if err != nil {
		return nil, err
	}
	properties[ShardIDArgument] = property
	// Pointers separate a JSON null element from a string. json.Unmarshal
	// decodes a null element of a []string as an empty string without an error.
	var requiredItems []*string
	if err := decodeOptional(schema["required"], &requiredItems); err != nil {
		return nil, err
	}
	required := make([]string, 0, len(requiredItems)+1)
	for _, item := range requiredItems {
		if item == nil {
			return nil, errors.New("input schema required must be an array of strings")
		}
		required = append(required, *item)
	}
	if !slices.Contains(required, ShardIDArgument) {
		required = append(required, ShardIDArgument)
	}
	if len(schema["type"]) == 0 || string(schema["type"]) == "null" {
		schema["type"] = json.RawMessage(`"object"`)
	}
	if schema["properties"], err = json.Marshal(properties); err != nil {
		return nil, err
	}
	if schema["required"], err = json.Marshal(required); err != nil {
		return nil, err
	}
	return json.Marshal(schema)
}

// decodeOptional leaves value unchanged when the JSON object member is absent.
func decodeOptional(raw json.RawMessage, value any) error {
	if len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, value)
}

func promptsWithShardID(prompts []mcp.Prompt) []mcp.Prompt {
	out := make([]mcp.Prompt, 0, len(prompts))
	for _, prompt := range prompts {
		// Prompt arguments are the only place prompt/get can carry routing data.
		if promptUsesReservedShardID(prompt) {
			continue
		}
		out = append(out, promptWithShardID(prompt))
	}
	return out
}

func promptWithShardID(prompt mcp.Prompt) mcp.Prompt {
	prompt.Arguments = append(append([]mcp.PromptArgument{}, prompt.Arguments...), mcp.PromptArgument{
		Name:        ShardIDArgument,
		Description: "DSX shard id from dsx_bridge_list_shards.",
		Required:    true,
	})
	return prompt
}

func promptUsesReservedShardID(prompt mcp.Prompt) bool {
	for _, arg := range prompt.Arguments {
		if arg.Name == ShardIDArgument {
			return true
		}
	}
	return false
}

func shardIDSchemaProperty() map[string]any {
	return map[string]any{
		"type":        "string",
		"description": "DSX shard id from dsx_bridge_list_shards.",
	}
}
