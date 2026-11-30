package web

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func get(t *testing.T, h http.Handler, method, path string) *http.Response {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec.Result()
}

func TestServesPageAndAssetsWithCSP(t *testing.T) {
	h := Handler()
	cases := map[string]string{"/": "text/html", "/index.html": "text/html", "/static/app.js": "javascript", "/static/app.css": "text/css",
		"/static/favicon.svg": "image/svg+xml"}
	for path, ct := range cases {
		res := get(t, h, "GET", path)
		if res.StatusCode != 200 || !strings.Contains(res.Header.Get("Content-Type"), ct) {
			t.Errorf("%s: %d %s", path, res.StatusCode, res.Header.Get("Content-Type"))
		}
		csp := res.Header.Get("Content-Security-Policy")
		for _, want := range []string{"script-src 'self'", "form-action 'none'", "frame-ancestors 'none'", "default-src 'none'"} {
			if !strings.Contains(csp, want) {
				t.Errorf("%s: CSP %q lacks %q", path, csp, want)
			}
		}
		if strings.Contains(csp, "unsafe") {
			t.Errorf("%s: CSP must not allow unsafe sources: %s", path, csp)
		}
	}
	for _, path := range []string{"/static/", "/static/nope.js", "/static/../web.go", "/other"} {
		if res := get(t, h, "GET", path); res.StatusCode != 404 && res.StatusCode != 301 {
			t.Errorf("%s: %d, want 404", path, res.StatusCode)
		}
	}
	if res := get(t, h, "POST", "/"); res.StatusCode != 405 {
		t.Errorf("POST /: %d", res.StatusCode)
	}
}

// TestNoInlineCode: the CSP forbids inline scripts, styles and handlers, so
// the markup must not contain any (they would silently not work).
func TestNoInlineCode(t *testing.T) {
	page, _ := fs.ReadFile(files, "static/index.html")
	for name, re := range map[string]*regexp.Regexp{
		"inline script":  regexp.MustCompile(`<script(?:\s[^>]*)?>\s*[^<\s]`),
		"script w/o src": regexp.MustCompile(`<script(?:(?:\s(?:defer|type="[^"]*"))*)\s*>`),
		"style element":  regexp.MustCompile(`<style`),
		"style attr":     regexp.MustCompile(`\sstyle=`),
		"event handler":  regexp.MustCompile(`\son[a-z]+=`),
		"external src":   regexp.MustCompile(`(?:src|href)="(?:https?:)?//`),
	} {
		if re.Match(page) {
			t.Errorf("index.html has %s", name)
		}
	}
	js, _ := fs.ReadFile(files, "static/app.js")
	for _, banned := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval(", "new Function"} {
		if strings.Contains(string(js), banned) {
			t.Errorf("app.js uses %s; build DOM with el() and textContent", banned)
		}
	}
}

// TestJavaScriptUnits runs app.js's pure functions in JavaScriptCore via
// osascript (macOS). Elsewhere the test is skipped.
func TestJavaScriptUnits(t *testing.T) {
	if _, err := exec.LookPath("osascript"); err != nil {
		t.Skip("osascript not available")
	}
	js, _ := fs.ReadFile(files, "static/app.js")
	harness := string(js) + `
var V = this.Vyom, out = [];
function eq(name, got, want) { if (JSON.stringify(got) !== JSON.stringify(want)) out.push(name + ': got ' + JSON.stringify(got) + ', want ' + JSON.stringify(want)); }
eq('bytes 0', V.bytes(0), '0 B');
eq('bytes 999', V.bytes(999), '999 B');
eq('bytes 1000', V.bytes(1000), '1.00 kB');
eq('bytes 618190', V.bytes(618190), '618 kB');
eq('bytes 5.81TB', V.bytes(5810786312706), '5.81 TB');
eq('bytes 45.3GB', V.bytes(45300000000), '45.3 GB');
eq('bytes neg', V.bytes(-2500), '-2.50 kB');
eq('count small', V.count(9999), '9,999');
eq('count K', V.count(12900), '12.9K');
eq('count M', V.count(6400000), '6.4M');
eq('count exact M', V.count(5000000), '5M');
eq('count 150K', V.count(150000), '150K');
eq('pct', V.pct(85.94), '85.9%');
eq('pct 0dp', V.pct(97.6, 0), '98%');
eq('pct nan', V.pct(NaN), '-');
eq('share', V.share(5, 0), 0);
eq('share clamp', V.share(15, 10), 1);
var segs = V.segments([{key:'a',value:80,cls:'emph',label:'A'},{key:'b',value:0,cls:'ctx',label:'B'},{key:'c',value:20,cls:'ctx2',label:'C'}]);
eq('segments drop zero', segs.map(function(s){return s.key}), ['a','c']);
eq('segments share', segs.map(function(s){return s.share}), [0.8,0.2]);
eq('segments inline', segs.map(function(s){return s.inline}), [true,true]);
eq('segments tiny not inline', V.segments([{value:95},{value:5}])[1].inline, false);
eq('route default', V.parseRoute(''), {view:'overview', id:''});
eq('route job', V.parseRoute('#/jobs/opt_1'), {view:'jobs', id:'opt_1'});
eq('route unknown', V.parseRoute('#/evil<script>'), {view:'overview', id:''});
eq('lastDays', V.lastDays(new Date(Date.UTC(2026,10,30,9,0)), 7), {from:'2026-11-23', to:'2026-11-30'});
eq('datetime', V.datetime('2026-11-30T14:05:09Z'), '2026-11-30 14:05');
eq('datetime bad', V.datetime('nope'), '-');
eq('terminal', [V.isTerminal('running'), V.isTerminal('partial')], [false, true]);
eq('label dry', V.entryLabel({operation:'generate-copy', status:'success', dry_run:true}), 'would write');
eq('label rejected', V.entryLabel({operation:'skipped', status:'skipped', reason:'quality gate: SSIM low'}), 'rejected');
eq('label deleted', V.entryLabel({operation:'delete-copy', status:'rolled_back'}), 'deleted');
JSON.stringify(out);
`
	dir := t.TempDir()
	path := filepath.Join(dir, "units.js")
	if err := os.WriteFile(path, []byte(harness), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("osascript", "-l", "JavaScript", path)
	stdout, err := cmd.Output()
	if err != nil {
		var stderr []byte
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = ee.Stderr
		}
		t.Fatalf("osascript: %v\n%s", err, stderr)
	}
	var failures []string
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(stdout))), &failures); err != nil {
		t.Fatalf("unexpected output %q: %v", stdout, err)
	}
	for _, f := range failures {
		t.Error(f)
	}
}
