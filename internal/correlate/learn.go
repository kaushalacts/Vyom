package correlate

import (
	"sort"
	"strings"
)

// transform rewrites a URL path into a storage key on one host: remove the
// leading path segments Strip, then prepend Add.
type transform struct {
	host, provider string
	strip, add     string // segments joined with "/", may be empty
}

// LearnedMapping is a per-host mapping inferred from the data. Rule() turns
// it into configuration that can be pinned in vyom.yaml.
type LearnedMapping struct {
	Host        string `json:"host"`
	Storage     string `json:"storage"`
	StripPrefix string `json:"strip_prefix"` // URL path prefix removed, e.g. "/assets"
	AddPrefix   string `json:"add_prefix"`   // key prefix added, e.g. "media/"
	// Evidence is how many URLs independently implied this mapping.
	Evidence int `json:"evidence"`
	// URLs is how many URLs it resolved.
	URLs int `json:"urls"`
}

// Rule converts the mapping into an explicit correlation rule.
func (m LearnedMapping) Rule() Rule {
	return Rule{
		Name:       "learned " + m.Host,
		Hosts:      []string{m.Host},
		PathPrefix: m.StripPrefix,
		KeyPrefix:  m.AddPrefix,
		Storage:    m.Storage,
	}
}

// learn infers transforms from file-name matches and applies them to the
// pending (still unresolved) entries.
func (p *Plan) learn(pending []*entry) []LearnedMapping {
	ci := p.c.cfg.CaseInsensitive
	votes := map[transform]int{}
	strength := map[transform]int{} // longest shared path suffix, in segments

	for _, e := range pending {
		cands := p.byBase[strings.ToLower(lastSeg(e.pu.segs))]
		if len(cands) == 0 {
			continue // stays no_object
		}
		best := 0
		var bestTs []transform
		for _, c := range cands {
			ks := splitPath(c.obj.Key)
			n := commonSuffix(e.pu.segs, ks, ci)
			if n == 0 || n < best {
				continue
			}
			t := transform{
				host: e.pu.host, provider: c.provider,
				strip: strings.Join(e.pu.segs[:len(e.pu.segs)-n], "/"),
				add:   strings.Join(ks[:len(ks)-n], "/"),
			}
			if n > best {
				best, bestTs = n, nil
			}
			if !containsT(bestTs, t) {
				bestTs = append(bestTs, t)
			}
		}
		switch {
		case best == 0:
			// file name matched only case-insensitively; stays no_object
		case len(bestTs) > 1:
			e.reason = ReasonAmbiguous
		default:
			t := bestTs[0]
			votes[t]++
			if best > strength[t] {
				strength[t] = best
			}
			e.reason = ReasonLowConfidence
		}
	}

	// Accept a transform on enough agreeing URLs, or on one URL sharing at
	// least a directory plus the file name with the key.
	minSupport := p.c.cfg.minSupport()
	var accepted []transform
	for t, v := range votes {
		if v >= minSupport || strength[t] >= 2 {
			accepted = append(accepted, t)
		}
	}
	// Most supported first; then the more specific (longer) strip prefix.
	sort.Slice(accepted, func(i, j int) bool {
		a, b := accepted[i], accepted[j]
		if votes[a] != votes[b] {
			return votes[a] > votes[b]
		}
		if len(a.strip) != len(b.strip) {
			return len(a.strip) > len(b.strip)
		}
		if a.host != b.host {
			return a.host < b.host
		}
		return a.add < b.add
	})

	// Reject transforms that fail on most URLs they apply to: a mapping that
	// only works for its own evidence is a coincidence, not a layout. Only
	// URLs whose file name exists somewhere in storage count against it; a
	// URL for a deleted blob says nothing about the layout.
	applies := func(t transform, e *entry) (string, bool) {
		if e.pu.host != t.host {
			return "", false
		}
		strip := splitPath(t.strip)
		if !hasSegPrefix(e.pu.segs, strip) || len(e.pu.segs) == len(strip) {
			return "", false
		}
		key := strings.Join(append(splitPath(t.add), e.pu.segs[len(strip):]...), "/")
		return key, true
	}
	var trusted []transform
	for _, t := range accepted {
		applicable, hits := 0, 0
		for _, e := range pending {
			if len(p.byBase[strings.ToLower(lastSeg(e.pu.segs))]) == 0 {
				continue
			}
			if key, ok := applies(t, e); ok {
				applicable++
				if _, _, found, _ := p.lookup(key, t.provider); found {
					hits++
				}
			}
		}
		if hits*2 >= applicable {
			trusted = append(trusted, t)
		}
	}

	applied := map[transform]int{}
	for _, e := range pending {
		for _, t := range trusted {
			key, ok := applies(t, e)
			if !ok {
				continue
			}
			if prov, obj, found, _ := p.lookup(key, t.provider); found {
				p.accept(e, prov, obj, MethodLearned)
				applied[t]++
				break
			}
		}
	}

	var out []LearnedMapping
	for _, t := range trusted {
		if applied[t] == 0 {
			continue
		}
		m := LearnedMapping{Host: t.host, Storage: t.provider, Evidence: votes[t], URLs: applied[t]}
		if t.strip != "" {
			m.StripPrefix = "/" + t.strip
		}
		if t.add != "" {
			m.AddPrefix = t.add + "/"
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Host != out[j].Host {
			return out[i].Host < out[j].Host
		}
		return out[i].URLs > out[j].URLs
	})
	return out
}

// commonSuffix counts trailing path segments shared by a and b.
func commonSuffix(a, b []string, ci bool) int {
	n := 0
	for i, j := len(a)-1, len(b)-1; i >= 0 && j >= 0; i, j = i-1, j-1 {
		if a[i] == b[j] || (ci && strings.EqualFold(a[i], b[j])) {
			n++
			continue
		}
		break
	}
	return n
}

func containsT(ts []transform, t transform) bool {
	for _, x := range ts {
		if x == t {
			return true
		}
	}
	return false
}
