// Package redact removes credentials from text before it goes into a log.
//
// Much of what the agent logs is text it did not write: the output of a build,
// the error of another program. Such text can hold a credential, for example in
// an address it names. So every line passes through here before it is stored or
// sent: the logs of apps and builds (logging.LogManager), the agent's own log
// (logging.SetupLogger) and the error of a failed call (messenger).
//
// Removed are:
//   - the credentials the agent gave to Docker (Remember), wherever they stand
//     as a word of their own;
//   - a JSON Web Token;
//   - the user and password of an address (scheme://user:password@host);
//   - the base64 text of a sign-in: "Authorization: Basic ...", the header
//     X-Registry-Auth, and "auth" in Docker's config.json.
//
// Everything else stays as it was written, image digests and hashes included.
package redact

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"
)

// Mark stands in a line for a credential that was removed.
const Mark = "[redacted]"

const (
	// minSecretLength: a shorter password is a word that other text holds too
	// (postgres, registry). It is removed from an address and from a sign-in,
	// where its place says what it is.
	minSecretLength = 12
	// minTokenUserLength: a user name this long is a token. Any other is no
	// secret, and says who signed in.
	minTokenUserLength = 40
	// maxSecrets bounds what is remembered, the newest first: a device uses a
	// handful of registries, but their passwords change over the agent's life.
	maxSecrets = 64
	// maxHeldOutput bounds the unfinished line Output holds back. It is
	// searched again with every message that goes on with it.
	maxHeldOutput = 8 * 1024
)

var (
	// The header of a token is a JSON object, which base64url begins with
	// "eyJ". A token that was cut off after its first dot counts as well.
	jwtPattern = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{8,}(?:\.[A-Za-z0-9_-]+)+`)

	// What stands between "://" and "@" of an address: a user and a password,
	// or a user name long enough to be a token. In a JSON text, characters
	// such as & are written \u0026. The digest that can follow is no part of
	// an address (docker-image://alpine:3@sha256:...): see String.
	userinfoPattern = regexp.MustCompile("://(?:" + userinfoChar + "*:" + userinfoChar + "*|" + userinfoChar + "{20,})@(?:sha256:|sha512:)?")

	// What stands before the base64 text of a sign-in, and the text: a header
	// as it is sent, or as JSON, Go or a shell writes it, and the entry of
	// Docker's config.json. Whether the text is a sign-in, its content says:
	// see holdsSignIn.
	signInPattern = regexp.MustCompile(`(?:(?i:authorization)["'\\]*[ \t]*[:=][ \t\["'\\]*(?i:basic)[ \t]+` +
		`|(?i:x-registry-auth)["'\\]*[ \t]*[:=][ \t\["'\\]*` +
		`|["']auth\\*["'][ \t]*:[ \t]*\\*["'])` +
		`([A-Za-z0-9+/_-]{4,})=*`)

	// signInPattern begins with nothing fixed, so it is slow to search with. No
	// sign-in is without one of these; "author" and "authenticated" are.
	signInMarks = []string{"asic", "ASIC", "egistry-", "EGISTRY-", `auth"`, `auth'`, `auth\`}

	// The last letter or digit of an escape is none of the text: \n, \u0026,
	// %3D, or the color a terminal is given.
	escapeAtEnd = regexp.MustCompile(`(?:\\[a-z]|\\u[0-9a-fA-F]{4}|%[0-9a-fA-F]{2}|\[[0-9;]*m)$`)
)

// maxEscapeLength is the longest escape that is looked for.
const maxEscapeLength = 24

const userinfoChar = "(?:[^\\s/\"'`<>\\\\]|\\\\u[0-9a-fA-F]{4})"

var (
	secretsMutex sync.Mutex
	secrets      []string // newest first

	// needles are the secrets in every form a line can hold them, the longest
	// first, so that a secret that contains another is removed whole.
	needles atomic.Pointer[[]string]
)

// Remember has the credentials of a registry removed from every line from now
// on. It is called with whatever is given to Docker to sign in with.
func Remember(user, password string) {
	var added []string
	if len(password) >= minSecretLength && !isJWT(password) {
		added = append(added, password)
	}
	if len(user) >= minTokenUserLength && !isJWT(user) {
		added = append(added, user)
	}
	if len(added) == 0 {
		return
	}

	secretsMutex.Lock()
	defer secretsMutex.Unlock()

	if len(secrets) >= len(added) && slices.Equal(secrets[:len(added)], added) {
		return
	}
	for _, secret := range secrets {
		if len(added) < maxSecrets && !slices.Contains(added, secret) {
			added = append(added, secret)
		}
	}
	secrets = added

	var forms []string
	for _, secret := range secrets {
		forms = append(forms, writtenForms(secret)...)
	}
	slices.SortFunc(forms, func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	forms = slices.Compact(forms)
	needles.Store(&forms)
}

// isJWT: a token is found by its form. Remembering each one would only push out
// the passwords, which have none.
func isJWT(secret string) bool {
	return jwtPattern.FindString(secret) == secret
}

// writtenForms is a secret as it is, in an address, and in a JSON text, which
// escapes &, < and > or leaves them.
func writtenForms(secret string) []string {
	forms := []string{secret, url.QueryEscape(secret), url.PathEscape(secret)}
	for _, escapeHTML := range []bool{true, false} {
		literal := quoted(secret, escapeHTML)
		forms = append(forms, literal[1:len(literal)-1])
	}
	return forms
}

func currentNeedles() []string {
	if current := needles.Load(); current != nil {
		return *current
	}
	return nil
}

// String returns text with its credentials replaced by Mark. Text without any
// is returned as it is, at the cost of a few substring searches: a log can be
// long, and nearly every line of it holds none.
func String(text string) string {
	if containsAny(text, currentNeedles()) {
		text = withoutSecrets(text)
	}
	if strings.Contains(text, "eyJ") {
		text = jwtPattern.ReplaceAllLiteralString(text, Mark)
	}
	if containsAny(text, signInMarks) {
		text = withoutSignIn(text)
	}
	if strings.Contains(text, "://") && strings.Contains(text, "@") {
		text = userinfoPattern.ReplaceAllStringFunc(text, func(match string) string {
			if !strings.HasSuffix(match, "@") {
				return match // an image and its digest
			}
			return "://" + Mark + "@"
		})
	}
	return text
}

func containsAny(text string, parts []string) bool {
	return slices.ContainsFunc(parts, func(part string) bool { return strings.Contains(text, part) })
}

// withoutSecrets removes the remembered credentials. A structured line, a JSON
// object that can stand behind a time or a name, stays valid JSON: its strings
// are taken one by one, as they read and not as they are escaped, and a number
// stays a number.
func withoutSecrets(text string) string {
	start := strings.IndexByte(text, '{')
	if start < 0 || !json.Valid([]byte(text[start:])) {
		return replaceSecrets(text)
	}

	var out strings.Builder
	out.WriteString(replaceSecrets(text[:start]))
	rest := text[start:]
	for {
		quote := strings.IndexByte(rest, '"')
		if quote < 0 {
			out.WriteString(rest)
			return out.String()
		}
		out.WriteString(rest[:quote])
		rest = rest[quote:]

		length := literalLength(rest)
		literal := rest[:length]
		rest = rest[length:]

		var value string
		if json.Unmarshal([]byte(literal), &value) == nil {
			if redacted := replaceSecrets(value); redacted != value {
				literal = quoted(redacted, false)
			}
		}
		out.WriteString(literal)
	}
}

// literalLength is the length of the JSON string that text begins with.
func literalLength(text string) int {
	for i := 1; i < len(text); i++ {
		switch text[i] {
		case '\\':
			i++
		case '"':
			return i + 1
		}
	}
	return len(text)
}

// quoted is text as a JSON string, with &, < and > escaped or not.
func quoted(text string, escapeHTML bool) string {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(escapeHTML)
	_ = encoder.Encode(text) // a string always encodes
	return strings.TrimSuffix(out.String(), "\n")
}

func replaceSecrets(text string) string {
	for _, needle := range currentNeedles() {
		text = replaceWhole(text, needle)
	}
	return text
}

// replaceWhole replaces needle where no letter or digit adjoins it: as a part
// of a longer word it is something else.
func replaceWhole(text, needle string) string {
	var out strings.Builder
	done := 0
	for from := 0; ; {
		at := strings.Index(text[from:], needle)
		if at < 0 {
			break
		}
		at += from
		end := at + len(needle)
		if endsInWord(text[:at]) || beginsWithWord(text[end:]) {
			from = at + 1
			continue
		}
		out.WriteString(text[done:at])
		out.WriteString(Mark)
		done, from = end, end
	}
	if done == 0 {
		return text
	}
	out.WriteString(text[done:])
	return out.String()
}

func endsInWord(text string) bool {
	last, _ := utf8.DecodeLastRuneInString(text)
	return isWordCharacter(last) && !escapeAtEnd.MatchString(text[max(0, len(text)-maxEscapeLength):])
}

func beginsWithWord(text string) bool {
	first, _ := utf8.DecodeRuneInString(text)
	return isWordCharacter(first)
}

func isWordCharacter(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

func withoutSignIn(text string) string {
	var out strings.Builder
	done := 0
	for _, match := range signInPattern.FindAllStringSubmatchIndex(text, -1) {
		if holdsSignIn(text[match[2]:match[3]]) {
			out.WriteString(text[done:match[2]])
			out.WriteString(Mark)
			done = match[1]
		}
	}
	if done == 0 {
		return text
	}
	out.WriteString(text[done:])
	return out.String()
}

// holdsSignIn reports whether a base64 text holds a user and a password
// (user:password), or the JSON object Docker sends them in, which has a colon
// as well. A text that was cut off counts up to where it is cut.
func holdsSignIn(encoded string) bool {
	encoded = strings.NewReplacer("-", "+", "_", "/").Replace(encoded)
	decoded, _ := base64.RawStdEncoding.DecodeString(encoded)
	user, _, found := bytes.Cut(decoded, []byte(":"))
	return found && utf8.Valid(user)
}

// Writer returns a writer that passes everything on to w without credentials.
// Each Write has to be a whole entry, as zerolog writes them.
func Writer(w io.Writer) io.Writer {
	return writer{w}
}

type writer struct{ to io.Writer }

func (w writer) Write(entry []byte) (int, error) {
	if _, err := io.WriteString(w.to, String(string(entry))); err != nil {
		return 0, err
	}
	return len(entry), nil
}

// Output redacts the messages Docker sends for one image build, in their
// order. Docker passes the output of a build step on as it is written, one
// {"stream": "..."} message for each piece, so that a credential can begin in
// one message and end in the next. Output holds back an unfinished line whose
// end may be the beginning of a credential, until the next message shows
// whether it is one. The messages before that end are logged as they came.
//
// The zero value is ready for use.
type Output struct {
	held string
}

type outputMessage struct {
	Stream string `json:"stream"`
}

// Next takes the build's next message and returns the messages to log now:
// none while the line is held back, two when the message ends a held line
// without continuing it.
func (o *Output) Next(message string) []string {
	text, isOutput := outputText(message)
	if !isOutput {
		return append(o.Rest(), String(message))
	}

	line := o.held + text
	from := strings.LastIndexByte(line, '\n') + 1 // the line is held from here
	start := from + credentialStart(line[from:])
	switch {
	case start == len(line) || len(line)-from > maxHeldOutput:
		from = len(line)
	case from == 0 && start >= len(o.held) && String(line) == String(o.held)+String(text):
		from = len(o.held) // what was held turned out to be none
	}

	asItCame := o.held == "" && from == len(line)
	o.held = line[from:]
	if asItCame {
		return []string{String(message)}
	}
	return encodeOutput(line[:from])
}

// Rest returns what is still held back when the build's messages have ended.
func (o *Output) Rest() []string {
	held := o.held
	o.held = ""
	return encodeOutput(held)
}

func outputText(message string) (string, bool) {
	if !strings.HasPrefix(message, `{"stream":`) {
		return "", false
	}
	var fields map[string]string
	if json.Unmarshal([]byte(message), &fields) != nil || len(fields) != 1 {
		return "", false
	}
	return fields["stream"], true
}

func encodeOutput(text string) []string {
	if text == "" {
		return nil
	}
	encoded, err := json.Marshal(outputMessage{Stream: String(text)})
	if err != nil {
		return nil // a string always encodes
	}
	return []string{string(encoded)}
}

var (
	// What the patterns above begin with, apart from an address.
	credentialStarts = []string{"eyJ", "authorization", "x-registry-auth", `"auth"`, `'auth'`}

	// The same patterns, broken off at the end of a line. A "/" ends the part
	// of an address in which a user and a password can stand.
	unfinishedToken    = regexp.MustCompile(`eyJ[A-Za-z0-9_-]*(?:\.[A-Za-z0-9_-]+)*\.?$`)
	unfinishedUserinfo = regexp.MustCompile("^://" + userinfoChar + `*(?:\\(?:u[0-9a-fA-F]{0,3})?)?$`)
	unfinishedSignIn   = regexp.MustCompile(`(?i)(?:x-registry-|["'])?auth(?:orization)?["'\\]*[ \t]*` +
		`(?:[:=][ \t\["'\\]*(?:[a-z]+[ \t]+)?[a-z0-9+/_=-]*)?$`)
)

// credentialStart returns where in a line that goes on a credential begins, or
// may begin, that has not ended with it; the line's length if nowhere. It may
// name a place too often: the end of the line is then logged a moment later.
func credentialStart(line string) int {
	start := len(line)
	for _, needle := range currentNeedles() {
		start = min(start, beginningAtEnd(line, needle))
	}
	for _, credential := range credentialStarts {
		start = min(start, beginningAtEnd(line, credential))
	}
	if strings.Contains(line, "eyJ") {
		if at := unfinishedToken.FindStringIndex(line); at != nil {
			start = min(start, at[0])
		}
	}
	if at := strings.LastIndex(line, "://"); at >= 0 && unfinishedUserinfo.MatchString(line[at:]) {
		start = min(start, at)
	} else if strings.HasSuffix(line, ":") || strings.HasSuffix(line, ":/") {
		start = min(start, strings.LastIndexByte(line, ':'))
	}
	if strings.Contains(line, "uth") || strings.Contains(line, "UTH") {
		if at := unfinishedSignIn.FindStringIndex(line); at != nil {
			start = min(start, at[0])
		}
	}
	return start
}

// beginningAtEnd returns where the longest beginning of credential stands that
// line ends in; the line's length if there is none. The last letter of a word
// is none: many a line breaks off after a word that ends in e or a.
func beginningAtEnd(line, credential string) int {
	for at := max(0, len(line)-len(credential)); at < len(line); at++ {
		if strings.EqualFold(line[at:], credential[:len(line)-at]) && (at < len(line)-1 || !endsInWord(line[:at])) {
			return at
		}
	}
	return len(line)
}
