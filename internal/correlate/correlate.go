// Package correlate maps CDN traffic to the storage objects that serve it.
//
// A CDN URL and a storage key rarely look the same. Between them sit origin
// path prefixes, container names in paths, several hostnames per container,
// query-string variants, resizing services and case or encoding differences.
// The engine resolves a URL in this order:
//
//  1. explicit rules from configuration, first match wins;
//  2. the direct mapping, URL path == storage key;
//  3. learned mappings: for URLs still unresolved, find stored objects with
//     the same file name, derive the prefix each match implies (strip P from
//     the path, add Q to the key), and accept a mapping per host once enough
//     URLs agree on it.
//
// Usage is two-pass so memory stays bounded by traffic, not by the inventory:
// build a Plan from traffic, stream the inventory through Plan.Add (which
// keeps only objects whose file name appears in traffic), then Resolve.
package correlate

import (
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/kaushalacts/vyom/pkg/models"
)

// Match methods reported in Stats.ByMethod and UnmatchedURL.Reason.
const (
	MethodDirect  = "direct"
	MethodLearned = "learned"
	// methodRulePrefix is followed by the rule name.
	methodRulePrefix = "rule:"

	ReasonNoObject      = "no_object"      // no stored object has this file name
	ReasonAmbiguous     = "ambiguous"      // several objects fit equally well
	ReasonLowConfidence = "low_confidence" // a file-name match no mapping confirmed
	ReasonBadURL        = "bad_url"        // the URL could not be parsed
)

// Correlator holds validated configuration. It is safe to reuse.
type Correlator struct {
	cfg   Config
	rules []compiledRule
}

// New validates cfg and returns a Correlator.
func New(cfg Config) (*Correlator, error) {
	rules, err := compileRules(cfg.Rules)
	if err != nil {
		return nil, err
	}
	return &Correlator{cfg: cfg, rules: rules}, nil
}

// parsedURL is a traffic URL broken into the parts matching needs.
type parsedURL struct {
	host  string // lowercase, no port
	path  string // decoded, leading slash
	segs  []string
	query url.Values
}

func parseURLLoose(raw string) (parsedURL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return parsedURL{}, err
	}
	p := u.Path
	if p == "" {
		p = "/"
	}
	return parsedURL{
		host:  strings.ToLower(u.Hostname()),
		path:  p,
		segs:  splitPath(p),
		query: u.Query(),
	}, nil
}

// entry is one distinct traffic URL.
type entry struct {
	url      string
	pu       parsedURL
	requests int64
	bytes    int64
	start    time.Time
	end      time.Time
	cdn      string
	skip     string // non-empty: not correlated (non-media or unparsable)

	// resolution
	provider string
	key      string
	method   string
	reason   string
}

type objRef struct {
	provider string
	obj      models.ObjectMetadata
}

// Plan is a correlation in progress.
type Plan struct {
	c        *Correlator
	entries  []*entry
	wantBase map[string]bool // lowercase file names worth indexing

	// provider -> normalized key -> objects (more than one only when
	// case-insensitive matching folds distinct keys together)
	objects   map[string]map[string][]models.ObjectMetadata
	byBase    map[string][]objRef // lowercase file name -> objects
	providers []string
	indexed   int
}

// Plan aggregates traffic by URL and prepares to receive the inventory.
func (c *Correlator) Plan(records []models.TrafficRecord) *Plan {
	p := &Plan{
		c:        c,
		wantBase: map[string]bool{},
		objects:  map[string]map[string][]models.ObjectMetadata{},
		byBase:   map[string][]objRef{},
	}
	byURL := map[string]*entry{}
	for _, r := range records {
		e, ok := byURL[r.URL]
		if !ok {
			e = &entry{url: r.URL, start: r.StartTime, end: r.EndTime, cdn: r.Provider}
			byURL[r.URL] = e
			p.entries = append(p.entries, e)
			if pu, err := parseURLLoose(r.URL); err != nil || pu.host == "" {
				e.skip = ReasonBadURL
			} else {
				e.pu = pu
				if !c.cfg.IncludeNonMedia && !looksLikeMedia(pu.path) {
					e.skip = "not_media"
				}
			}
		}
		e.requests += r.Requests
		e.bytes += r.BytesDelivered
		if !r.StartTime.IsZero() && (e.start.IsZero() || r.StartTime.Before(e.start)) {
			e.start = r.StartTime
		}
		if r.EndTime.After(e.end) {
			e.end = r.EndTime
		}
	}

	for _, e := range p.entries {
		if e.skip != "" {
			continue
		}
		p.want(lastSeg(e.pu.segs))
		for _, r := range c.rules {
			if k := r.key(e.pu); k != "" {
				p.want(lastSeg(splitPath(k)))
			}
		}
	}
	return p
}

func (p *Plan) want(base string) {
	if base != "" {
		p.wantBase[strings.ToLower(base)] = true
	}
}

// Wants reports whether an object key could match any traffic URL. Callers
// streaming a large inventory can use it to avoid building metadata.
func (p *Plan) Wants(key string) bool {
	return p.wantBase[strings.ToLower(lastSeg(splitPath(key)))]
}

// Add offers one stored object from the named storage provider. Objects that
// cannot match any traffic URL are dropped; it reports whether obj was kept.
func (p *Plan) Add(provider string, obj models.ObjectMetadata) bool {
	if obj.Key == "" || !p.Wants(obj.Key) {
		return false
	}
	m, ok := p.objects[provider]
	if !ok {
		m = map[string][]models.ObjectMetadata{}
		p.objects[provider] = m
		p.providers = append(p.providers, provider)
		sort.Strings(p.providers)
	}
	nk := p.norm(obj.Key)
	m[nk] = append(m[nk], obj)
	base := strings.ToLower(lastSeg(splitPath(obj.Key)))
	p.byBase[base] = append(p.byBase[base], objRef{provider: provider, obj: obj})
	p.indexed++
	return true
}

// Indexed returns how many objects Add kept.
func (p *Plan) Indexed() int { return p.indexed }

func (p *Plan) norm(key string) string {
	if p.c.cfg.CaseInsensitive {
		return strings.ToLower(key)
	}
	return key
}

// lookup finds key in one provider, or in all when provider is "".
func (p *Plan) lookup(key, provider string) (prov string, obj models.ObjectMetadata, found, ambiguous bool) {
	nk := p.norm(key)
	hits := 0
	for _, pr := range p.providers {
		if provider != "" && pr != provider {
			continue
		}
		objs := p.objects[pr][nk]
		if len(objs) == 0 {
			continue
		}
		hits += len(objs)
		prov, obj = pr, objs[0]
	}
	switch {
	case hits == 1:
		return prov, obj, true, false
	case hits > 1:
		return "", models.ObjectMetadata{}, false, true
	default:
		return "", models.ObjectMetadata{}, false, false
	}
}

// Result is the outcome of a correlation.
type Result struct {
	// Assets are matched storage objects with aggregated traffic, largest
	// BytesDelivered first.
	Assets []models.Asset `json:"assets"`
	// Unmatched are media URLs that could not be mapped, largest first.
	Unmatched []UnmatchedURL `json:"unmatched"`
	// Learned are the per-host mappings inferred from the data.
	Learned []LearnedMapping `json:"learned,omitempty"`
	Stats   Stats            `json:"stats"`
}

// UnmatchedURL explains why a URL has no storage object.
type UnmatchedURL struct {
	URL      string `json:"url"`
	Requests int64  `json:"requests"`
	Bytes    int64  `json:"bytes_delivered"`
	Reason   string `json:"reason"`
}

// Stats summarizes coverage. Bytes figures cover correlated (media) URLs.
type Stats struct {
	URLs           int            `json:"urls"`
	SkippedURLs    int            `json:"skipped_urls"`
	SkippedBytes   int64          `json:"skipped_bytes"`
	CandidateURLs  int            `json:"candidate_urls"`
	CandidateBytes int64          `json:"candidate_bytes"`
	MatchedURLs    int            `json:"matched_urls"`
	MatchedBytes   int64          `json:"matched_bytes"`
	Assets         int            `json:"assets"`
	IndexedObjects int            `json:"indexed_objects"`
	ByMethod       map[string]int `json:"by_method"`
	ByReason       map[string]int `json:"by_reason"`
}

// MatchedBytesShare is the fraction of candidate bytes that were matched.
func (s Stats) MatchedBytesShare() float64 {
	if s.CandidateBytes == 0 {
		return 0
	}
	return float64(s.MatchedBytes) / float64(s.CandidateBytes)
}

// Resolve maps every URL and returns the result.
func (p *Plan) Resolve() Result {
	var pending []*entry
	for _, e := range p.entries {
		if e.skip != "" {
			continue
		}
		if !p.resolveRules(e) && !p.resolveDirect(e) {
			pending = append(pending, e)
		}
	}

	var learned []LearnedMapping
	if p.c.cfg.autoDetect() && len(pending) > 0 {
		learned = p.learn(pending)
	}
	for _, e := range pending {
		if e.method == "" && e.reason == "" {
			e.reason = ReasonNoObject
		}
	}
	return p.result(learned)
}

func (p *Plan) resolveRules(e *entry) bool {
	for _, r := range p.c.rules {
		k := r.key(e.pu)
		if k == "" {
			continue
		}
		prov, obj, found, amb := p.lookup(k, r.Storage)
		if found {
			p.accept(e, prov, obj, methodRulePrefix+r.label)
			return true
		}
		if amb && e.reason == "" {
			e.reason = ReasonAmbiguous
		}
	}
	return false
}

func (p *Plan) resolveDirect(e *entry) bool {
	k := strings.Join(e.pu.segs, "/")
	if k == "" {
		return false
	}
	prov, obj, found, amb := p.lookup(k, "")
	if found {
		p.accept(e, prov, obj, MethodDirect)
		return true
	}
	if amb {
		e.reason = ReasonAmbiguous
	}
	return false
}

func (p *Plan) accept(e *entry, provider string, obj models.ObjectMetadata, method string) {
	e.provider, e.key, e.method, e.reason = provider, obj.Key, method, ""
}

func (p *Plan) result(learned []LearnedMapping) Result {
	res := Result{Learned: learned, Stats: Stats{
		ByMethod: map[string]int{}, ByReason: map[string]int{}, IndexedObjects: p.indexed,
	}}
	type assetKey struct{ provider, key string }
	assets := map[assetKey]*models.Asset{}
	canonicalBytes := map[assetKey]int64{}
	var order []assetKey

	for _, e := range p.entries {
		res.Stats.URLs++
		if e.skip != "" {
			res.Stats.SkippedURLs++
			res.Stats.SkippedBytes += e.bytes
			continue
		}
		res.Stats.CandidateURLs++
		res.Stats.CandidateBytes += e.bytes
		if e.method == "" {
			res.Stats.ByReason[e.reason]++
			res.Unmatched = append(res.Unmatched, UnmatchedURL{URL: e.url, Requests: e.requests, Bytes: e.bytes, Reason: e.reason})
			continue
		}
		res.Stats.MatchedURLs++
		res.Stats.MatchedBytes += e.bytes
		method := e.method
		if strings.HasPrefix(method, methodRulePrefix) {
			res.Stats.ByMethod["rule"]++
		}
		res.Stats.ByMethod[method]++

		ak := assetKey{e.provider, e.key}
		a, ok := assets[ak]
		if !ok {
			_, obj, _, _ := p.lookup(e.key, e.provider)
			a = &models.Asset{
				StorageKey:      obj.Key,
				StorageProvider: e.provider,
				CDNProvider:     e.cdn,
				ContentType:     obj.ContentType,
				Format:          formatOf(obj),
				SizeBytes:       obj.SizeBytes,
				LastModified:    obj.LastModified,
				ETag:            obj.ETag,
				FirstSeen:       e.start,
				LastSeen:        e.end,
			}
			assets[ak] = a
			order = append(order, ak)
		}
		a.Requests += e.requests
		a.BytesDelivered += e.bytes
		if e.bytes > canonicalBytes[ak] || a.URL == "" {
			a.URL, canonicalBytes[ak] = e.url, e.bytes
		}
		if !e.start.IsZero() && (a.FirstSeen.IsZero() || e.start.Before(a.FirstSeen)) {
			a.FirstSeen = e.start
		}
		if e.end.After(a.LastSeen) {
			a.LastSeen = e.end
		}
	}

	for _, k := range order {
		res.Assets = append(res.Assets, *assets[k])
	}
	sort.SliceStable(res.Assets, func(i, j int) bool {
		if res.Assets[i].BytesDelivered != res.Assets[j].BytesDelivered {
			return res.Assets[i].BytesDelivered > res.Assets[j].BytesDelivered
		}
		return res.Assets[i].StorageKey < res.Assets[j].StorageKey
	})
	sort.SliceStable(res.Unmatched, func(i, j int) bool {
		if res.Unmatched[i].Bytes != res.Unmatched[j].Bytes {
			return res.Unmatched[i].Bytes > res.Unmatched[j].Bytes
		}
		return res.Unmatched[i].URL < res.Unmatched[j].URL
	})
	res.Stats.Assets = len(res.Assets)
	if res.Assets == nil {
		res.Assets = []models.Asset{}
	}
	if res.Unmatched == nil {
		res.Unmatched = []UnmatchedURL{}
	}
	return res
}

// formatOf prefers the stored content type, then the key's extension.
func formatOf(obj models.ObjectMetadata) string {
	if f := models.MediaFromContentType(obj.ContentType); models.KindForFormat(string(f)) == models.KindImage ||
		models.KindForFormat(string(f)) == models.KindVideo {
		return string(f)
	}
	return string(models.MediaFromPath(obj.Key))
}

// mediaKinds are the kinds Vyom correlates by default.
var mediaKinds = map[models.MediaKind]bool{models.KindImage: true, models.KindVideo: true, models.KindAudio: true}

// looksLikeMedia is false only for paths whose extension is clearly not
// media. Extension-less paths are kept: many image services use IDs.
func looksLikeMedia(p string) bool {
	f := models.MediaFromPath(p)
	if f == models.FormatUnknown {
		return true
	}
	return mediaKinds[models.KindForFormat(string(f))]
}

func lastSeg(segs []string) string {
	if len(segs) == 0 {
		return ""
	}
	return segs[len(segs)-1]
}

// String renders a short coverage summary.
func (s Stats) String() string {
	return fmt.Sprintf("%d/%d media URLs matched (%.1f%% of media bytes), %d assets",
		s.MatchedURLs, s.CandidateURLs, 100*s.MatchedBytesShare(), s.Assets)
}
