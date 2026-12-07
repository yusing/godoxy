package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"

	"github.com/goccy/go-yaml"
)

const (
	swaggerJSONPath = "internal/api/v1/docs/swagger.json"
	swaggerYAMLPath = "internal/api/v1/docs/swagger.yaml"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "fix-swagger: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	raw, err := os.ReadFile(swaggerJSONPath)
	if err != nil {
		return err
	}

	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil {
		return err
	}

	// Emit swagger.yaml with goccy/go-yaml before normalizing x-nullable/x-omitempty
	// so keys stay sorted lexicographically and avoid yaml.v2 sort cycles.
	yamlBytes, err := yaml.Marshal(data)
	if err != nil {
		return err
	}
	if err := os.WriteFile(swaggerYAMLPath, yamlBytes, 0o644); err != nil {
		return err
	}

	if defs, ok := data["definitions"].(map[string]any); ok {
		if _, ok := defs["netip.Addr"].(map[string]any); ok {
			// MarshalText()
			defs["netip.Addr"] = map[string]any{
				"anyOf": []any{
					map[string]any{"type": "string", "format": "ipv4"},
					map[string]any{"type": "string", "format": "ipv6"},
				},
				"x-nullable":  false,
				"x-omitempty": false,
			}
		}
		for _, v := range defs {
			setNonNullable(v)
		}
	}

	for k, v := range data {
		if k != "definitions" {
			setOperationID(v)
		}
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(data); err != nil {
		return err
	}
	return os.WriteFile(swaggerJSONPath, bytes.TrimSuffix(buf.Bytes(), []byte("\n")), 0o644)
}

func boolVal(v any) bool {
	b, _ := v.(bool)
	return b
}

func setNonNullable(v any) {
	m, ok := v.(map[string]any)
	if !ok {
		return
	}
	if _, ok := m["x-nullable"]; !ok {
		// swagger-typescript-api v13 no longer derives optional properties
		// from x-omitempty. It still uses x-nullable for that distinction, so
		// preserve the backend's omission contract in generated clients.
		m["x-nullable"] = boolVal(m["x-omitempty"])
	}
	if _, ok := m["x-omitempty"]; !ok && !boolVal(m["x-nullable"]) {
		m["x-omitempty"] = false
	}
	typ, ok := m["type"].(string)
	if !ok {
		return
	}
	if typ == "object" {
		if props, ok := m["properties"].(map[string]any); ok {
			if req, ok := m["required"].([]any); ok {
				required := make(map[string]struct{}, len(req))
				for _, r := range req {
					if name, ok := r.(string); ok {
						required[name] = struct{}{}
					}
				}
				for k, prop := range props {
					if _, ok := required[k]; ok {
						setNonNullable(prop)
					}
				}
			} else {
				for _, prop := range props {
					setNonNullable(prop)
				}
			}
		}
	}
	if typ == "array" {
		if items, ok := m["items"].([]any); ok {
			for _, item := range items {
				setNonNullable(item)
			}
		}
	}
}

func setOperationID(v any) {
	m, ok := v.(map[string]any)
	if !ok {
		return
	}
	if id, ok := m["x-id"]; ok {
		m["operationId"] = id
		return
	}
	for _, child := range m {
		setOperationID(child)
	}
}
