package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path"
	"strings"

	"github.com/goccy/go-yaml"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/yusing/godoxy/internal/common"
	"github.com/yusing/godoxy/internal/route"
	"github.com/yusing/godoxy/internal/routevalidate"
	"github.com/yusing/godoxy/internal/serialization"
	"github.com/yusing/godoxy/internal/watcher"
	gperr "github.com/yusing/goutils/errs"
)

type FileProvider struct {
	fileName string
	path     string
	l        zerolog.Logger
}

func FileProviderImpl(filename string) (ProviderImpl, error) {
	impl := &FileProvider{
		fileName: filename,
		path:     path.Join(common.ConfigBasePath, filename),
		l:        log.With().Str("type", "file").Str("name", filename).Logger(),
	}
	_, err := os.Stat(impl.path)
	if err != nil {
		return nil, err
	}
	return impl, nil
}

func removeXPrefix(m map[string]any) error {
	for alias := range m {
		if strings.HasPrefix(alias, "x-") {
			delete(m, alias)
		}
	}
	return nil
}

// The generic map decoder retains partially populated values on error.
// A file reload may apply valid siblings, so only publish complete entries.
type fileRoutes route.Routes

func (routes *fileRoutes) UnmarshalMap(definitions map[string]any) error {
	decoded := make(route.Routes, len(definitions))
	var errs gperr.Builder
	for alias, definition := range definitions {
		if strings.TrimSpace(alias) == "" {
			errs.Adds("empty alias")
			continue
		}
		if err := serialization.MapUnmarshalValidate(map[string]any{alias: definition}, &decoded); err != nil {
			delete(decoded, alias)
			errs.Add(err)
		}
	}
	*routes = fileRoutes(decoded)
	return errs.Error()
}

func validate(data []byte) (routes route.Routes, err error) {
	err = serialization.UnmarshalValidate(data, (*fileRoutes)(&routes), yaml.Unmarshal, removeXPrefix)
	return routes, err
}

// validateWithFingerprints is validate that also returns, per alias, a hash of
// the route's definition, so a reload can tell which routes actually changed.
// The hash is taken from the same decoded map the routes are built from
// (anchors resolved, environment references expanded, x- keys removed), so
// its keys are the loaded aliases.
func validateWithFingerprints(data []byte) (routes route.Routes, fps map[string]string, err error) {
	err = serialization.UnmarshalValidate(data, (*fileRoutes)(&routes), yaml.Unmarshal, removeXPrefix, func(m map[string]any) error {
		fps = fingerprintDefinitions(m)
		return nil
	})
	return routes, fps, err
}

// fingerprintDefinitions hashes each definition as canonical JSON (map keys
// sorted).
func fingerprintDefinitions(defs map[string]any) map[string]string {
	fps := make(map[string]string, len(defs))
	for alias, def := range defs {
		b, err := json.Marshal(def)
		if err != nil {
			continue
		}
		sum := sha256.Sum256(b)
		fps[alias] = hex.EncodeToString(sum[:])
	}
	return fps
}

func Validate(ctx context.Context, data []byte) (err error) {
	routes, err := validate(data)
	var errs gperr.Builder
	errs.Add(err)
	for alias, r := range routes {
		if r == nil {
			continue
		}
		r.Alias = alias
		errs.AddSubject(routevalidate.ValidateAddressSources(ctx, r), alias)
		routevalidate.ResolveProxmox(ctx, r)
		if r.Idlewatcher != nil {
			if err := r.Idlewatcher.ValidateResolved(); err != nil {
				errs.AddSubject(gperr.PrependSubject(err, "idlewatcher"), alias)
			}
		}
	}
	return errs.Error()
}

func (p *FileProvider) String() string {
	return p.fileName
}

func (p *FileProvider) ShortName() string {
	return strings.Split(p.fileName, ".")[0]
}

func (p *FileProvider) IsExplicitOnly() bool {
	return false
}

func (p *FileProvider) Logger() *zerolog.Logger {
	return &p.l
}

func (p *FileProvider) loadRoutesImpl(context.Context) (route.Routes, error) {
	data, err := os.ReadFile(p.path)
	if err != nil {
		return nil, err
	}
	routes, fps, err := validateWithFingerprints(data)
	if err != nil && len(routes) == 0 {
		return nil, err
	}
	for alias, r := range routes {
		if r == nil {
			r = new(route.Route)
			routes[alias] = r
		}
		// These definitions reference content outside this file. Rebuild them on
		// reload rather than treating an unchanged pathname as unchanged content.
		if r.RuleFile != "" || r.SSLTrustedCertificate != "" || r.SSLCertificate != "" || r.SSLCertificateKey != "" {
			continue
		}
		r.SetSourceFingerprint(fps[alias])
	}
	return routes, err
}

func (p *FileProvider) NewWatcher() watcher.Watcher {
	return watcher.NewConfigFileWatcher(p.fileName)
}
