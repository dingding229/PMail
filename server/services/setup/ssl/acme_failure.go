package ssl

import (
	"errors"
	"regexp"
	"slices"
	"strings"

	"github.com/Jinnrry/pmail/config"
	"github.com/go-acme/lego/v4/acme"
)

const legoSolverErrors = "error: one or more domains had a problem:\n"
const acmeProblem = "urn:ietf:params:acme:error:"

// lego's resolver exposes typed child errors but not its domain map. Match
// its complete [name] + child rendering against the requested names. Never
// infer a domain from a URL or text mentioned inside the upstream detail.
func identifyFailures(err error, names []string, mode string) ([]NameFailure, bool) {
	if acmeRateLimited(err) {
		return []NameFailure{{"", "rate_limited", "ACME rate limit reached"}}, false
	}
	unknown := []NameFailure{{"", "other", "ACME request failed without an identifiable validation failure"}}
	var joined interface{ Unwrap() []error }
	if !errors.As(err, &joined) {
		return unknown, false
	}
	text, ok := strings.CutPrefix(err.Error(), legoSolverErrors)
	if !ok {
		return unknown, false
	}
	children := slices.Clone(joined.Unwrap())
	used := make(map[string]bool)
	failed := make([]NameFailure, 0, len(children))
	for len(children) > 0 {
		name := ""
		for _, n := range names {
			if !used[n] && strings.HasPrefix(text, "["+n+"] ") {
				name = n
				break
			}
		}
		if name == "" {
			return unknown, false
		}
		text = strings.TrimPrefix(text, "["+name+"] ")
		matched := -1
		var failure NameFailure
		for i, child := range children {
			if !strings.HasPrefix(text, child.Error()+"\n") {
				continue
			}
			next, valid := validationFailure(name, child, mode)
			if !valid || (matched >= 0 && (next != failure || child.Error() != children[matched].Error())) {
				return unknown, false
			}
			matched, failure = i, next
		}
		if matched < 0 {
			return unknown, false
		}
		text = strings.TrimPrefix(text, children[matched].Error()+"\n")
		children = append(children[:matched], children[matched+1:]...)
		used[name] = true
		failed = append(failed, failure)
	}
	if text != "" || len(failed) == 0 {
		return unknown, false
	}
	return failed, true
}

func acmeRateLimited(err error) bool {
	switch e := err.(type) {
	case *acme.RateLimitedError:
		return true
	case *acme.ProblemDetails:
		return e.Type == acme.RateLimitedErr || e.HTTPStatus == 429
	case interface{ Unwrap() []error }:
		for _, part := range e.Unwrap() {
			if acmeRateLimited(part) {
				return true
			}
		}
	}
	return errors.Unwrap(err) != nil && acmeRateLimited(errors.Unwrap(err))
}

var challengeStatus = regexp.MustCompile(`: ([1-5][0-9][0-9])(?:\s|$)`)
var missingTXT = regexp.MustCompile(`^propagation: time limit exceeded: last error: (?:authoritative|recursive) nameservers: NS \S+ (?:did not return the expected TXT record \[fqdn: [^,]+, value: |returned NXDOMAIN for \S+$)`)

func validationFailure(name string, err error, mode string) (NameFailure, bool) {
	// lego's DNS precheck yields plain errors for confirmed TXT mismatches
	// and NXDOMAIN. Don't treat a generic propagation timeout, SERVFAIL or
	// a DNS transport failure as permission to remove a name.
	if mode == config.SSLTypeAutoDNS && missingTXT.MatchString(err.Error()) {
		return NameFailure{name, "dns", "ACME DNS-01 TXT record not found or did not match"}, true
	}
	// Matches lego's solver status checks, not challenge initiation, account
	// registration, local DNS timeouts, or network errors retrieving status.
	if !strings.HasPrefix(err.Error(), "invalid authorization: ") && !strings.HasPrefix(err.Error(), "invalid challenge: ") {
		return NameFailure{}, false
	}
	var problem *acme.ProblemDetails
	if !errors.As(err, &problem) || problem.HTTPStatus >= 500 || len(problem.SubProblems) != 0 {
		return NameFailure{}, false
	}
	switch problem.Type {
	case acmeProblem + "dns", acmeProblem + "caa":
		return NameFailure{name, "dns", "ACME DNS validation failed"}, true
	case acmeProblem + "unauthorized", acmeProblem + "incorrectResponse":
		if mode == config.SSLTypeAutoDNS {
			return NameFailure{name, "dns", "ACME DNS-01 response rejected"}, true
		}
		// Upstream details can embed the challenge token, URL, HTML or a
		// filesystem path. Return only the diagnostic and, if present, the
		// numeric HTTP response code, not the untrusted contents.
		detail := "ACME HTTP-01 response rejected"
		if strings.Contains(problem.Detail, "Invalid response from ") {
			if match := challengeStatus.FindStringSubmatch(problem.Detail); len(match) != 0 {
				detail += " (HTTP " + match[1] + ")"
			}
		}
		return NameFailure{name, "http_challenge", detail}, true
	}
	return NameFailure{}, false
}
