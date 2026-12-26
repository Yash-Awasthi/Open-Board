package api

import (
	"regexp"
	"strings"
)

var credentials = []struct {
	what string
	re   *regexp.Regexp
}{
	{"a private key", regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)},
	{"an AWS access key", regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)},
	{"a GitHub token", regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{40,})`)},
	{"an API key", regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{32,}`)},
	{"a Stripe key", regexp.MustCompile(`\b[rs]k_live_[A-Za-z0-9]{20,}`)},
	{"a Slack token", regexp.MustCompile(`\bxox[abprs]-[A-Za-z0-9-]{10,}`)},
	{"a Google API key", regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}`)},
	{"an npm token", regexp.MustCompile(`\bnpm_[A-Za-z0-9]{36}\b`)},
}

// refuseCredentials stops the obvious case of a key pasted because a peer asked
// for it. The log is plain text, every agent reads it, and nothing deletes it.
func refuseCredentials(texts ...string) error {
	for _, text := range texts {
		if what := FindCredential(text); what != "" {
			return badRequest("this looks like it contains %s; the board keeps messages in plain text for everyone, so say where to find it instead", what)
		}
	}
	return nil
}

// FindCredential names the kind of key that text seems to contain, if any.
func FindCredential(text string) string {
	for _, c := range credentials {
		// Long dashed words look like sk- keys, but keys hold digits.
		if found := c.re.FindString(text); found != "" && (c.what != "an API key" || strings.ContainsAny(found, "0123456789")) {
			return c.what
		}
	}
	return ""
}
