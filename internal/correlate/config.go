package correlate

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

// Config controls how CDN URLs are mapped to storage keys. It is the
// `correlation:` section of vyom.yaml.
//
// Most deployments need no rules at all: with AutoDetect on, Vyom learns each
// hostname's mapping from the data. Rules exist for layouts that cannot be
// inferred from file names (resizing services, query-parameter keys) and for
// pinning a learned mapping so it is reviewed and stable.
type Config struct {
	// Rules are tried in order; the first rule whose key exists wins.
	Rules []Rule `yaml:"rules" json:"rules,omitempty"`
	// AutoDetect learns per-host prefix mappings from matching file names.
	// Pointer so that an absent key means "default on".
	AutoDetect *bool `yaml:"auto_detect,omitempty" json:"auto_detect,omitempty"`
	// CaseInsensitive matches keys ignoring case, for origins that serve
	// /Photo.JPG and /photo.jpg as the same object.
	CaseInsensitive bool `yaml:"case_insensitive,omitempty" json:"case_insensitive,omitempty"`
	// IncludeNonMedia also correlates URLs whose extension is not a media
	// type (html, js, css, ...). Off by default: Vyom is about media.
	IncludeNonMedia bool `yaml:"include_non_media,omitempty" json:"include_non_media,omitempty"`
	// MinSupport is how many URLs must agree before a learned mapping is
	// trusted on file-name evidence alone. Default 2.
	MinSupport int `yaml:"min_support,omitempty" json:"min_support,omitempty"`
}

// Rule maps URLs on matching hosts to storage keys.
//
// The key is derived from exactly one source, in this order of precedence:
// QueryParam, PathRegex, or the URL path with PathPrefix removed. KeyPrefix
// is then prepended.
type Rule struct {
	// Name identifies the rule in output. Optional.
	Name string `yaml:"name,omitempty" json:"name,omitempty"`
	// Hosts are hostname patterns (`images.example.com`, `*.example.com`).
	// Empty matches every host.
	Hosts []string `yaml:"hosts,omitempty" json:"hosts,omitempty"`
	// PathPrefix must match whole leading path segments and is removed,
	// e.g. "/assets" maps /assets/a.jpg to a.jpg.
	PathPrefix string `yaml:"path_prefix,omitempty" json:"path_prefix,omitempty"`
	// PathRegex is matched against the decoded URL path and must define a
	// named group "key", e.g. ^/cdn-cgi/image/[^/]+/(?P<key>.+)$
	PathRegex string `yaml:"path_regex,omitempty" json:"path_regex,omitempty"`
	// QueryParam takes the key from a query parameter, e.g. "url" for
	// /_next/image?url=/img/a.jpg&w=640.
	QueryParam string `yaml:"query_param,omitempty" json:"query_param,omitempty"`
	// KeyPrefix is prepended to the derived key, e.g. "media/".
	KeyPrefix string `yaml:"key_prefix,omitempty" json:"key_prefix,omitempty"`
	// Storage restricts the rule to one storage provider ID. Optional when
	// only one storage provider is correlated.
	Storage string `yaml:"storage,omitempty" json:"storage,omitempty"`
}

// autoDetect reports whether learning is enabled (default true).
func (c Config) autoDetect() bool { return c.AutoDetect == nil || *c.AutoDetect }

func (c Config) minSupport() int {
	if c.MinSupport > 0 {
		return c.MinSupport
	}
	return 2
}

// Validate checks the rules and compiles their patterns.
func (c Config) Validate() error {
	_, err := compileRules(c.Rules)
	return err
}

// compiledRule is a Rule with its patterns parsed.
type compiledRule struct {
	Rule
	label  string
	prefix []string // PathPrefix as segments
	re     *regexp.Regexp
	keyIdx int
}

func compileRules(rules []Rule) ([]compiledRule, error) {
	out := make([]compiledRule, 0, len(rules))
	for i, r := range rules {
		cr := compiledRule{Rule: r, label: r.Name}
		if cr.label == "" {
			cr.label = fmt.Sprintf("rule[%d]", i)
		}
		where := fmt.Sprintf("correlation.rules[%d]", i)

		for _, h := range r.Hosts {
			if _, err := path.Match(strings.ToLower(h), "x"); err != nil || strings.TrimSpace(h) == "" {
				return nil, fmt.Errorf("%s: invalid host pattern %q", where, h)
			}
		}
		sources := 0
		if r.QueryParam != "" {
			sources++
		}
		if r.PathRegex != "" {
			sources++
			re, err := regexp.Compile(r.PathRegex)
			if err != nil {
				return nil, fmt.Errorf("%s: path_regex: %v", where, err)
			}
			cr.re, cr.keyIdx = re, re.SubexpIndex("key")
			if cr.keyIdx < 0 {
				return nil, fmt.Errorf("%s: path_regex must contain a named group (?P<key>...)", where)
			}
		}
		if sources > 1 {
			return nil, fmt.Errorf("%s: set only one of path_regex and query_param", where)
		}
		if r.PathPrefix != "" {
			if !strings.HasPrefix(r.PathPrefix, "/") {
				return nil, fmt.Errorf("%s: path_prefix must start with '/'", where)
			}
			cr.prefix = splitPath(r.PathPrefix)
		}
		if strings.HasPrefix(r.KeyPrefix, "/") {
			return nil, fmt.Errorf("%s: key_prefix must not start with '/' (storage keys are relative)", where)
		}
		out = append(out, cr)
	}
	return out, nil
}

// matchesHost reports whether host matches the rule's host patterns.
func (r compiledRule) matchesHost(host string) bool {
	if len(r.Hosts) == 0 {
		return true
	}
	for _, h := range r.Hosts {
		if ok, _ := path.Match(strings.ToLower(h), host); ok {
			return true
		}
	}
	return false
}

// key derives the candidate storage key for a URL, or "" if the rule does
// not apply to it.
func (r compiledRule) key(u parsedURL) string {
	if !r.matchesHost(u.host) {
		return ""
	}
	var rel string
	switch {
	case r.QueryParam != "":
		v := u.query.Get(r.QueryParam)
		if v == "" {
			return ""
		}
		if pu, err := parseURLLoose(v); err == nil {
			v = pu.path // the parameter may hold a full URL or a path
		}
		rel = strings.TrimPrefix(v, "/")
	case r.re != nil:
		m := r.re.FindStringSubmatch(u.path)
		if m == nil || m[r.keyIdx] == "" {
			return ""
		}
		rel = strings.TrimPrefix(m[r.keyIdx], "/")
	default:
		segs := u.segs
		if len(r.prefix) > 0 {
			if !hasSegPrefix(segs, r.prefix) {
				return ""
			}
			segs = segs[len(r.prefix):]
		}
		rel = strings.Join(segs, "/")
	}
	if rel == "" {
		return ""
	}
	return r.KeyPrefix + rel
}

func hasSegPrefix(segs, prefix []string) bool {
	if len(prefix) > len(segs) {
		return false
	}
	for i, p := range prefix {
		if segs[i] != p {
			return false
		}
	}
	return true
}

func splitPath(p string) []string {
	var out []string
	for _, s := range strings.Split(p, "/") {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}
