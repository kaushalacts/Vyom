package cloudfront

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func collect(t *testing.T, log string, needHost bool) ([]logEntry, parseStats, error) {
	t.Helper()
	var out []logEntry
	st, err := parseLog(strings.NewReader(log), needHost, func(e logEntry) { out = append(out, e) })
	return out, st, err
}

func TestParseLogLegacy(t *testing.T) {
	log := string(legacyLog(
		hit{when: at(2, 1, 2), host: cfA, hostHeader: "Img.Example", stem: "/a%20b.jpg", bytes: 12, ctype: "image/jpeg"},
	))
	got, st, err := collect(t, log, true)
	if err != nil || st.rows != 1 || st.skipped != 0 {
		t.Fatalf("err=%v stats=%+v", err, st)
	}
	want := logEntry{when: at(2, 1, 2), host: "img.example", path: "/a%20b.jpg", contentType: "image/jpeg", bytes: 12}
	if got[0] != want {
		t.Errorf("entry = %+v, want %+v", got[0], want)
	}
}

// Standard logging v2 can write a subset of fields in any order.
func TestParseLogCustomFields(t *testing.T) {
	log := "#Version: 1.0\n#Fields: cs-uri-stem sc-bytes time date x-host-header\n" +
		"/p.avif\t99\t10:11:12\t2026-11-02\tcdn.example\n" +
		"short line\n"
	got, st, err := collect(t, log, true)
	if err != nil {
		t.Fatal(err)
	}
	if st.rows != 1 || st.skipped != 1 {
		t.Errorf("stats = %+v, want 1 row and 1 skipped", st)
	}
	if got[0].host != "cdn.example" || got[0].bytes != 99 || !got[0].when.Equal(time.Date(2026, 11, 2, 10, 11, 12, 0, time.UTC)) {
		t.Errorf("entry = %+v", got[0])
	}
}

func TestParseLogMissingFields(t *testing.T) {
	_, _, err := collect(t, "#Fields: date time cs-uri-stem\n", true)
	if !errors.Is(err, errMalformedLog) || !strings.Contains(err.Error(), "sc-bytes") {
		t.Fatalf("err = %v", err)
	}
	// Without a host field the log is usable only with public_base_url.
	hostless := "#Fields: date time sc-bytes cs-uri-stem\n2026-11-02\t00:00:00\t5\t/x.jpg\n"
	if _, _, err := collect(t, hostless, true); !errors.Is(err, errMalformedLog) {
		t.Fatalf("hostless with needHost: err = %v", err)
	}
	if got, _, err := collect(t, hostless, false); err != nil || len(got) != 1 {
		t.Fatalf("hostless without needHost: %v %+v", err, got)
	}
}

func TestParseLogSkipsBadLines(t *testing.T) {
	log := "#Fields: date time sc-bytes cs-uri-stem x-host-header\n" +
		"2026-11-02\t00:00:00\tlots\t/x.jpg\th\n" + // bytes not a number
		"not-a-date\t00:00:00\t1\t/x.jpg\th\n" +
		"2026-11-02\t00:00:00\t1\tx.jpg\th\n" + // stem without "/"
		"2026-11-02\t00:00:00\t1\t/x.jpg\th\n"
	got, st, err := collect(t, log, true)
	if err != nil || len(got) != 1 || st.skipped != 3 {
		t.Fatalf("err=%v got=%d stats=%+v", err, len(got), st)
	}
}

func TestParseLogLineTooLong(t *testing.T) {
	log := "#Fields: date time sc-bytes cs-uri-stem x-host-header\n" + strings.Repeat("x", maxLineBytes+1) + "\n"
	if _, _, err := collect(t, log, true); !errors.Is(err, errMalformedLog) {
		t.Fatalf("err = %v", err)
	}
}

func TestFileHour(t *testing.T) {
	day := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	for rest, want := range map[string]int{"00.abc.gz": 0, "23.x": 23, "7.x": -1, "24.x": -1, "ab.x": -1, "05": -1} {
		h, ok := fileHour(day, rest)
		if want < 0 {
			if ok {
				t.Errorf("%q: got %s, want no match", rest, h)
			}
			continue
		}
		if !ok || h.Hour() != want {
			t.Errorf("%q: got %s %v, want hour %d", rest, h, ok, want)
		}
	}
}
