package routeApi

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/yusing/godoxy/internal/route"
	"github.com/yusing/godoxy/internal/routing"
)

// ReadOnlyBearerKey is set on the Gin context by the API read-only bearer
// middleware to indicate the caller authenticated with GODOXY_API_READONLY_TOKEN.
const ReadOnlyBearerKey = "godoxy.readOnlyBearer"

func isReadOnlyBearer(c *gin.Context) bool {
	return c != nil && c.GetBool(ReadOnlyBearerKey)
}

type RouteType struct {
	route.Route
	PublicURLs []string `json:"public_urls,omitempty" extensions:"x-omitempty"` // Public HTTP URLs derived from runtime domains and listeners
} // @name RouteWithPublicURLs

type routeResponse struct {
	Route      routing.Route
	PublicURLs []string
	Redact     bool
}

func (r routeResponse) MarshalJSONTo(enc *jsontext.Encoder) error {
	// Preserve the consuming encoder's route payload: Gin uses v1 options,
	// while WebSocket updates use v2 options.
	data, err := json.Marshal(r.Route, enc.Options())
	if err != nil {
		return err
	}
	if r.Redact {
		data, err = redactRouteJSON(data, enc.Options())
		if err != nil {
			return err
		}
	}
	return json.MarshalEncode(enc, &struct {
		Route      jsontext.Value `json:",embed"`
		PublicURLs []string       `json:"public_urls,omitempty"`
	}{data, r.PublicURLs})
}

func redactRouteJSON(data []byte, opts json.Options) ([]byte, error) {
	var obj map[string]any
	if err := json.Unmarshal(data, &obj, opts); err != nil {
		return nil, err
	}
	delete(obj, "middlewares")
	delete(obj, "rules")
	delete(obj, "access_log")

	if container, ok := obj["container"].(map[string]any); ok {
		delete(container, "labels")
		redactDockerCfgField(container, "docker_cfg")
		if idwCfg, ok := container["idlewatcher_config"].(map[string]any); ok {
			redactIdlewatcherDocker(idwCfg)
		}
	}
	if idw, ok := obj["idlewatcher"].(map[string]any); ok {
		redactIdlewatcherDocker(idw)
	}
	return json.Marshal(obj, opts)
}

func redactIdlewatcherDocker(idw map[string]any) {
	if dockerObj, ok := idw["docker"].(map[string]any); ok {
		redactDockerCfgField(dockerObj, "docker_cfg")
	}
}

func redactDockerCfgField(parent map[string]any, key string) {
	switch v := parent[key].(type) {
	case string:
		if v != "" {
			parent[key] = stripURLUserinfo(v)
		}
	case map[string]any:
		if rawURL, ok := v["url"].(string); ok && rawURL != "" {
			v["url"] = stripURLUserinfo(rawURL)
		}
	}
}

func stripURLUserinfo(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		if strings.Contains(rawURL, "@") {
			return ""
		}
		return rawURL
	}
	if u.User == nil {
		return rawURL
	}
	u.User = nil
	return u.String()
}
