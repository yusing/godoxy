package iconlist

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lithammer/fuzzysearch/fuzzy"
	"github.com/puzpuzpuz/xsync/v4"
	"github.com/rs/zerolog/log"
	"github.com/yusing/godoxy/internal/common"
	"github.com/yusing/godoxy/internal/homepage/icons"
	"github.com/yusing/godoxy/internal/serialization"
	gperr "github.com/yusing/goutils/errs"
	httputils "github.com/yusing/goutils/http"
	"github.com/yusing/goutils/intern"
	strutils "github.com/yusing/goutils/strings"
	"github.com/yusing/goutils/task"
)

type (
	IconMap  = *xsync.Map[icons.Key, *icons.Meta]
	IconList []string
	iconData map[icons.Key]*icons.Meta

	// IconMetaSearch is the /api/v1/icons search result. It lists the file
	// formats and variants explicitly rather than embedding icons.Meta, so
	// cache-only fields such as DisplayName and Tag stay out of the response.
	IconMetaSearch struct {
		SVG   bool `json:"SVG"`
		PNG   bool `json:"PNG"`
		WebP  bool `json:"WebP"`
		Light bool `json:"Light"`
		Dark  bool `json:"Dark"`

		Source icons.Source `json:"Source"`
		Ref    string       `json:"Ref"`

		rank int
	} // @name IconMetaSearch
)

const updateInterval = 2 * time.Hour

var iconsCache atomic.Pointer[xsync.Map[icons.Key, *icons.Meta]]

const (
	walkxcodeIcons = "https://cdn.jsdelivr.net/gh/homarr-labs/dashboard-icons@master/tree.json"
	selfhstIcons   = "https://raw.githubusercontent.com/selfhst/icons/refs/heads/main/index.json"
)

type provider struct{}

func (p provider) HasIcon(u *icons.URL) bool {
	return HasIcon(u)
}

func init() {
	iconsCache.Store(NewIconMap())
	icons.SetProvider(provider{})
}

func InitCache() {
	m, migrated, err := loadIconCache(common.IconListCachePath)
	save := migrated
	switch {
	case err != nil:
		log.Error().Err(err).Msg("failed to load icons")
	case m.Size() == 0:
		if err := updateIcons(m); err != nil {
			log.Error().Err(err).Msg("failed to update icons")
		}
	case missingSelfhstMetadata(m):
		// Caches written before DisplayName and Tag were persisted lack them, so
		// routes would get generic names and categories until the next
		// background update. Refresh now and keep the cached list on failure.
		log.Info().Msg("icons cache lacks selfh.st metadata, refreshing")
		fresh := NewIconMap(xsync.WithPresize(m.Size()))
		if err := updateIcons(fresh); err != nil {
			log.Error().Err(err).Msg("failed to refresh icons, using cached list")
		} else {
			m = fresh
			save = true
			log.Info().Int("icons", m.Size()).Msg("icons list updated")
		}
	default:
		log.Info().
			Int("icons", m.Size()).
			Msg("icons loaded")
	}
	if save {
		if err := saveIconCache(common.IconListCachePath, m); err != nil {
			log.Warn().Err(err).Msg("failed to save icons cache")
		}
	}

	iconsCache.Store(m)

	task.OnProgramExit("save_icons_cache", func() {
		if err := saveIconCache(common.IconListCachePath, iconsCache.Load()); err != nil {
			log.Warn().Err(err).Msg("failed to save icons cache")
		}
	})

	go backgroundUpdateIcons()
}

func NewIconMap(options ...func(*xsync.MapConfig)) *xsync.Map[icons.Key, *icons.Meta] {
	return xsync.NewMap[icons.Key, *icons.Meta](options...)
}

func loadIconCache(path string) (IconMap, bool, error) {
	data := make(iconData)
	currentErr := serialization.LoadFileIfExist(path, &data, strutils.UnmarshalJSON)
	if currentErr == nil {
		return newIconMap(data), false, nil
	}

	// Backward compatible with the cache wrapper used before the plain map format.
	oldFormat := struct {
		Icons      iconData
		LastUpdate time.Time
	}{}
	legacyErr := serialization.LoadFileIfExist(path, &oldFormat, strutils.UnmarshalJSON)
	if legacyErr != nil {
		return NewIconMap(), false, gperr.Multiline().
			Addf("current format: %v", currentErr).
			Addf("legacy format: %v", legacyErr)
	}
	return newIconMap(oldFormat.Icons), true, nil
}

func newIconMap(data iconData) IconMap {
	m := NewIconMap(xsync.WithPresize(len(data)))
	for key, meta := range data {
		m.Store(key, meta)
	}
	return m
}

// missingSelfhstMetadata reports whether any selfh.st entry lacks a display
// name. selfh.st names every icon, so an empty one means the cache was written
// without metadata. Tag is not checked because it is legitimately empty.
func missingSelfhstMetadata(m IconMap) bool {
	for key, meta := range m.Range {
		if source, _ := key.SourceRef(); source == icons.SourceSelfhSt && meta.DisplayName == "" {
			return true
		}
	}
	return false
}

func saveIconCache(path string, m IconMap) error {
	data := xsync.ToPlainMap(m)
	return serialization.SaveFile(path, &data, 0o644, strutils.MarshalJSON)
}

func backgroundUpdateIcons() {
	ticker := time.NewTicker(updateInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			log.Info().Msg("updating icon data")
			newCache := NewIconMap(xsync.WithPresize(iconsCache.Load().Size()))
			if err := updateIcons(newCache); err != nil {
				log.Error().Err(err).Msg("failed to update icons")
			} else {
				// swap old cache with new cache
				iconsCache.Store(newCache)
				// save it to disk
				err := saveIconCache(common.IconListCachePath, newCache)
				if err != nil {
					log.Warn().Err(err).Msg("failed to save icons")
				}
				log.Info().Int("icons", newCache.Size()).Msg("icons list updated")
			}
		case <-task.RootContext().Done():
			return
		}
	}
}

func ListAvailableIcons() IconMap {
	return iconsCache.Load()
}

// isExtensionPrefix reports whether s begins an image extension, so a reference
// that is still being typed or edited ("immich.sv") matches like a complete one.
func isExtensionPrefix(s string) bool {
	for _, ext := range []string{"svg", "png", "webp"} {
		if strutils.HasPrefixFold(ext, s) {
			return true
		}
	}
	return false
}

// parseKeyword splits an icon reference such as "@selfhst/immich-dark.svg" into
// the source it names and the bare reference to match against.
// Keywords that are not icon references are returned unchanged with an empty source.
func parseKeyword(keyword string) (icons.Source, string) {
	prefix, ref, ok := strings.Cut(keyword, "/")
	if !ok || !strings.HasPrefix(prefix, "@") {
		return "", keyword
	}
	source := icons.Source(strings.ToLower(prefix))
	switch source {
	case icons.SourceWalkXCode, icons.SourceSelfhSt:
	default:
		return "", keyword
	}
	if name, extension, ok := strings.CutLast(ref, "."); ok && isExtensionPrefix(extension) {
		ref = name
	}
	for _, variant := range []string{"-light", "-dark"} {
		if strutils.HasSuffixFold(ref, variant) {
			ref = ref[:len(ref)-len(variant)]
			break
		}
	}
	return source, ref
}

func SearchIcons(keyword string, limit int) []*IconMetaSearch {
	sourceFilter, keyword := parseKeyword(keyword)
	if keyword == "" {
		return []*IconMetaSearch{}
	}

	if limit == 0 {
		limit = 10
	}

	searchLimit := min(limit*5, 50)

	results := make([]*IconMetaSearch, 0, searchLimit)

	sortByRank := func(a, b *IconMetaSearch) int {
		return a.rank - b.rank
	}

	dashedKeyword := strings.ReplaceAll(keyword, " ", "-")
	whitespacedKeyword := strings.ReplaceAll(keyword, "-", " ")

	icons := ListAvailableIcons()
	for k, icon := range icons.Range {
		source, ref := k.SourceRef()
		if sourceFilter != "" && source != sourceFilter {
			continue
		}

		var rank int
		switch {
		case strings.EqualFold(ref, dashedKeyword):
			// exact match: best rank, use source as tiebreaker (lower index = higher priority)
			rank = 0
		case strutils.HasPrefixFold(ref, dashedKeyword):
			// prefix match: rank by how much extra the name has (shorter = better)
			rank = 100 + len(ref) - len(dashedKeyword)
		case strutils.HasPrefixFold(dashedKeyword, ref+"-"):
			// keyword is a suffixed form of the icon: immich-server -> immich
			rank = 200 + len(dashedKeyword) - len(ref)
		case strutils.ContainsFold(ref, dashedKeyword) || strutils.ContainsFold(icon.DisplayName, whitespacedKeyword):
			// contains match
			rank = 500 + len(ref) - len(dashedKeyword)
		default:
			rank = fuzzy.RankMatchFold(keyword, ref)
			if rank == -1 || rank > 3 {
				continue
			}
			rank += 1000
		}

		ranked := &IconMetaSearch{
			SVG:    icon.SVG,
			PNG:    icon.PNG,
			WebP:   icon.WebP,
			Light:  icon.Light,
			Dark:   icon.Dark,
			Source: source,
			Ref:    ref,
			rank:   rank,
		}
		results = append(results, ranked)
	}

	slices.SortStableFunc(results, sortByRank)

	// Extract results and limit to the requested count
	return results[:min(len(results), limit)]
}

func HasIcon(icon *icons.URL) bool {
	if icon.Extra == nil {
		return false
	}
	if common.IsTest {
		return true
	}
	meta, ok := ListAvailableIcons().Load(icon.Extra.Key)
	if !ok {
		return false
	}
	switch icon.Extra.FileType {
	case "png":
		return meta.PNG && (!icon.Extra.IsLight || meta.Light) && (!icon.Extra.IsDark || meta.Dark)
	case "svg":
		return meta.SVG && (!icon.Extra.IsLight || meta.Light) && (!icon.Extra.IsDark || meta.Dark)
	case "webp":
		return meta.WebP && (!icon.Extra.IsLight || meta.Light) && (!icon.Extra.IsDark || meta.Dark)
	default:
		return false
	}
}

type HomepageMeta struct {
	DisplayName string
	Tag         string
}

func GetMetadata(ref string) (HomepageMeta, bool) {
	_, meta, ok := lookupCatalogIcon(icons.SourceSelfhSt, ref)
	// these info is not available in walkxcode
	// if !ok {
	// 	meta, ok = iconsCache.Icons[icons.NewIconKey(icons.IconSourceWalkXCode, ref)]
	// }
	if !ok {
		return HomepageMeta{}, false
	}
	return HomepageMeta{
		DisplayName: meta.DisplayName,
		Tag:         meta.Tag,
	}, true
}

func updateIcons(m IconMap) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	errs := gperr.NewGroup("update icons")
	errs.Go(func() error {
		return UpdateWalkxCodeIcons(ctx, m)
	})
	errs.Go(func() error {
		return UpdateSelfhstIcons(ctx, m)
	})
	return errs.Wait().Error()
}

var (
	httpGet    = httpGetImpl
	httpClient = &http.Client{
		Timeout: 5 * time.Second,
	}
)

func httpGetImpl(ctx context.Context, url string) ([]byte, func([]byte), error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, nil, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()

	return httputils.ReadAllBody(resp)
}

/*
	UpdateWalkxCodeIcons updates the icon map with the icons from walkxcode.

format:

	{
		"png": [
			"*.png",
		],
		"svg": [
			"*.svg",
		],
		"webp": [
			"*.webp",
		]
	}
*/
func UpdateWalkxCodeIcons(ctx context.Context, m IconMap) error {
	body, release, err := httpGet(ctx, walkxcodeIcons)
	if err != nil {
		return err
	}

	data := make(map[string][]string)
	err = strutils.UnmarshalJSON(body, &data)
	release(body)
	if err != nil {
		return err
	}

	for fileType, files := range data {
		var setExt func(icon *icons.Meta)
		switch fileType {
		case "png":
			setExt = func(icon *icons.Meta) { icon.PNG = true }
		case "svg":
			setExt = func(icon *icons.Meta) { icon.SVG = true }
		case "webp":
			setExt = func(icon *icons.Meta) { icon.WebP = true }
		}
		for _, f := range files {
			f = strings.TrimSuffix(f, "."+fileType)
			isLight := strings.HasSuffix(f, "-light")
			if isLight {
				f = strings.TrimSuffix(f, "-light")
			}
			isDark := strings.HasSuffix(f, "-dark")
			if isDark {
				f = strings.TrimSuffix(f, "-dark")
			}
			key := icons.NewKey(icons.SourceWalkXCode, f)
			icon, ok := m.Load(key)
			if !ok {
				icon = new(icons.Meta)
				m.Store(key, icon)
			}
			setExt(icon)
			if isLight {
				icon.Light = true
			}
			if isDark {
				icon.Dark = true
			}
		}
	}
	return nil
}

/*
format:

	{
			"Name": "2FAuth",
			"Reference": "2fauth",
			"SVG": "Yes",
			"PNG": "Yes",
			"WebP": "Yes",
			"Light": "Yes",
			"Dark": "Yes",
			"Tag": "",
			"Category": "Self-Hosted",
			"CreatedAt": "2024-08-16 00:27:23+00:00"
	}
*/

func UpdateSelfhstIcons(ctx context.Context, m IconMap) error {
	type SelfhStIcon struct {
		Name      string
		Reference string
		SVG       string
		PNG       string
		WebP      string
		Light     string
		Dark      string
		Tags      string
	}

	body, release, err := httpGet(ctx, selfhstIcons)
	if err != nil {
		return err
	}

	data := make([]SelfhStIcon, 0)
	err = strutils.UnmarshalJSON(body, &data) //nolint:musttag
	release(body)
	if err != nil {
		return err
	}

	for _, item := range data {
		var tag string
		if item.Tags != "" {
			tag, _, _ = strings.Cut(item.Tags, ",")
			tag = strings.TrimSpace(tag)
		}
		icon := &icons.Meta{
			DisplayName: item.Name,
			Tag:         intern.Make(tag).Value(),
			SVG:         item.SVG == "Yes",
			PNG:         item.PNG == "Yes",
			WebP:        item.WebP == "Yes",
			Light:       item.Light == "Yes",
			Dark:        item.Dark == "Yes",
		}
		key := icons.NewKey(icons.SourceSelfhSt, item.Reference)
		m.Store(key, icon)
	}
	return nil
}
