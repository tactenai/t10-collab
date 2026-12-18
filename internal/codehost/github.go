// Package codehost takes events from a work group's code host: the hooks a
// work group owner adds, the signed deliveries they carry, and the workflow
// moves those make. See docs/code-host.md.
package codehost

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
)

// ProviderGitHub is the one code host collab reads.
const ProviderGitHub = "github"

// Kinds of Event. Merged, ChecksFailed and Closed are the stage code events
// (workgroups.CodeMerged and the rest); Head only records a pull request's
// latest commit.
const (
	KindMerged       = "merged"
	KindChecksFailed = "checks_failed"
	KindClosed       = "closed"
	KindHead         = "head"
)

// Event is what collab reads out of one delivery about one pull request.
// Nothing else of the payload is kept.
type Event struct {
	Kind string
	// PullURL is the pull request's web address, normalized.
	PullURL string
	// HeadSHA is the commit the event is about: the pull request's head, or
	// the commit a check ran on.
	HeadSHA string
	// Check and CheckURL name a failed check and where to see it.
	Check, CheckURL string
}

// ErrUnread means collab doesn't read this event type at all.
var ErrUnread = errors.New("collab doesn't read this event")

// Secret is a hook's secret: derived from the deployment's key, so it's never
// stored.
func Secret(key, tenantID, hookID string) string {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(tenantID + ":" + hookID))
	return hex.EncodeToString(mac.Sum(nil))
}

// Signed reports whether signature, X-Hub-Signature-256, is body's
// HMAC-SHA256 under secret, compared in constant time.
func Signed(secret string, body []byte, signature string) bool {
	got, ok := strings.CutPrefix(signature, "sha256=")
	if !ok {
		return false
	}
	raw, err := hex.DecodeString(got)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hmac.Equal(raw, mac.Sum(nil))
}

// Sign is the X-Hub-Signature-256 of body under secret, as GitHub sends it.
func Sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// NormalizeURL is a pull request address as collab compares it: https, the
// host in lower case, the path without a trailing slash, and no query or
// fragment. It returns "" for anything that isn't an https address.
func NormalizeURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return ""
	}
	return "https://" + strings.ToLower(u.Host) + strings.TrimRight(u.EscapedPath(), "/")
}

type repository struct {
	HTMLURL string `json:"html_url"`
}

type prRef struct {
	Number int `json:"number"`
}

// pullURL is a pull request's address from the repository's and its number.
func pullURL(repo repository, number int) string {
	base := NormalizeURL(repo.HTMLURL)
	if base == "" || number <= 0 {
		return ""
	}
	return base + "/pull/" + strconv.Itoa(number)
}

func failed(conclusion string) bool { return conclusion == "failure" || conclusion == "timed_out" }

// ReadGitHub reads a GitHub delivery of event (X-GitHub-Event). It returns
// ErrUnread for an event type collab doesn't read, and no events for one it
// reads that says nothing it acts on, such as a check that passed.
func ReadGitHub(event string, body []byte) ([]Event, error) {
	switch event {
	case "pull_request":
		var p struct {
			Action      string     `json:"action"`
			Number      int        `json:"number"`
			Repository  repository `json:"repository"`
			PullRequest struct {
				HTMLURL string `json:"html_url"`
				Merged  bool   `json:"merged"`
				Head    struct {
					SHA string `json:"sha"`
				} `json:"head"`
			} `json:"pull_request"`
		}
		if err := json.Unmarshal(body, &p); err != nil {
			return nil, err
		}
		u := NormalizeURL(p.PullRequest.HTMLURL)
		if u == "" {
			u = pullURL(p.Repository, p.Number)
		}
		if u == "" {
			return nil, nil
		}
		ev := Event{PullURL: u, HeadSHA: p.PullRequest.Head.SHA}
		switch p.Action {
		case "closed":
			ev.Kind = KindClosed
			if p.PullRequest.Merged {
				ev.Kind = KindMerged
			}
		case "opened", "reopened", "synchronize":
			ev.Kind = KindHead
		default:
			return nil, nil
		}
		return []Event{ev}, nil
	case "check_suite":
		var p struct {
			Action     string     `json:"action"`
			Repository repository `json:"repository"`
			CheckSuite struct {
				Conclusion   string  `json:"conclusion"`
				HeadSHA      string  `json:"head_sha"`
				PullRequests []prRef `json:"pull_requests"`
				App          struct {
					Name string `json:"name"`
				} `json:"app"`
			} `json:"check_suite"`
		}
		if err := json.Unmarshal(body, &p); err != nil {
			return nil, err
		}
		if p.Action != "completed" || !failed(p.CheckSuite.Conclusion) {
			return nil, nil
		}
		name := "check suite"
		if p.CheckSuite.App.Name != "" {
			name = p.CheckSuite.App.Name + " check suite"
		}
		link := ""
		if base := NormalizeURL(p.Repository.HTMLURL); base != "" && p.CheckSuite.HeadSHA != "" {
			link = base + "/commit/" + url.PathEscape(p.CheckSuite.HeadSHA) + "/checks"
		}
		return checks(p.Repository, p.CheckSuite.PullRequests, p.CheckSuite.HeadSHA, name+" "+p.CheckSuite.Conclusion, link), nil
	case "check_run":
		var p struct {
			Action     string     `json:"action"`
			Repository repository `json:"repository"`
			CheckRun   struct {
				Name         string  `json:"name"`
				Conclusion   string  `json:"conclusion"`
				HeadSHA      string  `json:"head_sha"`
				HTMLURL      string  `json:"html_url"`
				PullRequests []prRef `json:"pull_requests"`
			} `json:"check_run"`
		}
		if err := json.Unmarshal(body, &p); err != nil {
			return nil, err
		}
		if p.Action != "completed" || !failed(p.CheckRun.Conclusion) {
			return nil, nil
		}
		name := "check " + p.CheckRun.Name
		return checks(p.Repository, p.CheckRun.PullRequests, p.CheckRun.HeadSHA, name+" "+p.CheckRun.Conclusion, NormalizeURL(p.CheckRun.HTMLURL)), nil
	}
	return nil, ErrUnread
}

// checks is a failed check's event for each pull request it names.
func checks(repo repository, pulls []prRef, sha, name, link string) []Event {
	var out []Event
	for _, pr := range pulls {
		if u := pullURL(repo, pr.Number); u != "" {
			out = append(out, Event{Kind: KindChecksFailed, PullURL: u, HeadSHA: sha, Check: name, CheckURL: link})
		}
	}
	return out
}
