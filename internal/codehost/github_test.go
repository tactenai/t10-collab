package codehost

import (
	"errors"
	"os"
	"reflect"
	"testing"
	"time"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/github/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

const pr42 = "https://github.com/acme/payments-api/pull/42"

func TestReadGitHub(t *testing.T) {
	for _, tc := range []struct {
		event, fixture string
		want           []Event
	}{
		{"pull_request", "pull_request_merged", []Event{{Kind: KindMerged, PullURL: pr42, HeadSHA: "def456"}}},
		{"pull_request", "pull_request_closed", []Event{{Kind: KindClosed, PullURL: pr42, HeadSHA: "def456"}}},
		{"pull_request", "pull_request_synchronize", []Event{{Kind: KindHead, PullURL: pr42, HeadSHA: "def456"}}},
		{"pull_request", "pull_request_opened", []Event{{Kind: KindHead, PullURL: pr42, HeadSHA: "abc123"}}},
		{"check_suite", "check_suite_failure", []Event{{Kind: KindChecksFailed, PullURL: pr42, HeadSHA: "abc123",
			Check: "GitHub Actions check suite failure", CheckURL: "https://github.com/acme/payments-api/commit/abc123/checks"}}},
		{"check_suite", "check_suite_success", nil},
		{"check_run", "check_run_timed_out", []Event{
			{Kind: KindChecksFailed, PullURL: pr42, HeadSHA: "abc123", Check: "check unit tests timed_out", CheckURL: "https://github.com/acme/payments-api/runs/7"},
			{Kind: KindChecksFailed, PullURL: "https://github.com/acme/payments-api/pull/43", HeadSHA: "abc123", Check: "check unit tests timed_out", CheckURL: "https://github.com/acme/payments-api/runs/7"},
		}},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			got, err := ReadGitHub(tc.event, fixture(t, tc.fixture))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

func TestUnreadEvent(t *testing.T) {
	if _, err := ReadGitHub("issues", []byte(`{}`)); !errors.Is(err, ErrUnread) {
		t.Fatalf("issues: %v, want ErrUnread", err)
	}
}

func TestNormalizeURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/acme/payments-api/pull/42":           pr42,
		"https://GitHub.com/acme/payments-api/pull/42/":          pr42,
		"https://github.com/acme/payments-api/pull/42?w=1#top":   pr42,
		" https://github.com/acme/payments-api/pull/42#issue-1 ": pr42,
		"http://github.com/acme/payments-api/pull/42":            "",
		"not a url": "",
	} {
		if got := NormalizeURL(in); got != want {
			t.Errorf("NormalizeURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSecretAndSignature(t *testing.T) {
	a := Secret("key", "ten_a", "hk_1")
	if a != Secret("key", "ten_a", "hk_1") || len(a) != 64 {
		t.Fatalf("secret %q isn't stable hex", a)
	}
	if a == Secret("key", "ten_b", "hk_1") || a == Secret("key", "ten_a", "hk_2") || a == Secret("other", "ten_a", "hk_1") {
		t.Fatal("secrets must differ by tenant, hook and key")
	}
	body := fixture(t, "pull_request_merged")
	if !Signed(a, body, Sign(a, body)) {
		t.Fatal("a signed body isn't taken")
	}
	for _, bad := range []string{"", Sign("wrong", body), "sha1=" + Sign(a, body)[7:], "sha256=zz"} {
		if Signed(a, body, bad) {
			t.Errorf("signature %q taken", bad)
		}
	}
}

func TestSixtyDeliveriesAMinute(t *testing.T) {
	l := &limiter{seen: map[string][]time.Time{}}
	now := time.Now()
	for i := 0; i < PerMinute; i++ {
		if !l.allow("hk_1", now) {
			t.Fatalf("delivery %d refused", i+1)
		}
	}
	if l.allow("hk_1", now) {
		t.Fatal("the 61st delivery in a minute was taken")
	}
	if !l.allow("hk_2", now) {
		t.Fatal("another hook was limited")
	}
	if !l.allow("hk_1", now.Add(time.Minute+time.Second)) {
		t.Fatal("a minute later the hook is still limited")
	}
}
