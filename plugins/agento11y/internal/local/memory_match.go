package local

import (
	"cmp"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

func memoryDirectory(raw string) (string, error) {
	if !filepath.IsAbs(raw) {
		return "", errMemoryInvalid
	}
	// Resolve before cleaning: link/.. is the parent of the link's target.
	dir, err := filepath.EvalSymlinks(raw)
	if err != nil || !filepath.IsAbs(dir) || !utf8.ValidString(dir) {
		return "", errMemoryInvalid
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return "", errMemoryInvalid
	}
	return dir, nil
}

// Index the parser's keys, not raw output. For example, "503 Service Unavailable"
// and "HTTP/1.1 503" must produce the same search term.
func (d memoryDiagnostic) tokens() []string {
	var tokens []string
	for _, keys := range []map[string]bool{d.codes, d.tests, d.words} {
		for key := range keys {
			tokens = append(tokens, key)
		}
	}
	return tokens
}

func (tx memoryTx) find(directory, query string, viewer bool) ([]memoryNote, []string, int, error) {
	if !filepath.IsAbs(directory) || filepath.Clean(directory) != directory {
		return nil, nil, 0, errMemoryInvalid
	}
	args := []any{tx.now}
	distance := map[string]int{}
	for dir := directory; ; dir = filepath.Dir(dir) {
		distance[dir] = len(distance)
		args = append(args, dir)
		if filepath.Dir(dir) == dir {
			break
		}
	}
	scope := `n.status='saved' AND n.expires_at>? AND n.directory IN (` + strings.Repeat("?,", len(args)-2) + `?)`
	var searched int
	if viewer {
		if err := tx.QueryRow(`SELECT count(*) FROM memory_note n WHERE `+scope, args...).Scan(&searched); err != nil {
			return nil, nil, 0, err
		}
	}
	q := parseMemoryDiagnostic(query)
	// With identifiers, match requires at least one of them. Common words
	// from the surrounding log would only add unrelated candidates.
	filter := q
	if len(q.codes)+len(q.tests) > 0 {
		filter.words = nil
	}
	tokens := filter.tokens()
	if len(tokens) == 0 {
		return []memoryNote{}, q.terms, searched, nil
	}
	for i, token := range tokens {
		tokens[i] = `"` + strings.ReplaceAll(token, `"`, `""`) + `"`
	}
	// FTS is a superset. A conflicting identifier can disqualify even the
	// highest-ranked hit, so apply the limit only after diagnostic matching.
	rows, err := tx.Query(`SELECT n.id,n.directory,n.problem,n.updated_at FROM memory_fts
		CROSS JOIN memory_note n ON n.rowid=memory_fts.rowid WHERE `+scope+` AND memory_fts MATCH ?`, append(args, strings.Join(tokens, " OR "))...)
	if err != nil {
		return nil, nil, 0, err
	}
	defer rows.Close()
	type candidate struct {
		id                           string
		updated                      time.Time
		identifiers, words, distance int
	}
	compare := func(a, b candidate) int {
		return cmp.Or(cmp.Compare(b.identifiers, a.identifiers), cmp.Compare(b.words, a.words),
			cmp.Compare(a.distance, b.distance), b.updated.Compare(a.updated), strings.Compare(a.id, b.id))
	}
	var best []candidate
	for rows.Next() {
		var c candidate
		var dir, problem string
		if err := rows.Scan(&c.id, &dir, &problem, &c.updated); err != nil {
			return nil, nil, 0, err
		}
		c.identifiers, c.words = q.match(parseMemoryDiagnostic(problem))
		if c.identifiers == 0 && c.words < 2 {
			continue
		}
		c.distance = distance[dir]
		best = append(best, c)
		slices.SortFunc(best, compare)
		best = best[:min(3, len(best))]
	}
	if err := rows.Err(); err != nil {
		return nil, nil, 0, err
	}
	matches := make([]memoryNote, len(best))
	for i, c := range best {
		matches[i], err = tx.note(c.id)
		if err != nil {
			return nil, nil, 0, err
		}
	}
	if viewer {
		err = tx.retrievals(matches, false)
	}
	return matches, q.terms, searched, err
}

var (
	memoryANSI = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)
	memoryCode = regexp.MustCompile(`(?i)^[a-z]+[0-9]{2,}$`)
	// Fixed-width types look like codes, but they describe values, not errors.
	memoryType = regexp.MustCompile(`(?i)^(?:[iuf]|u?int|float|complex)(?:16|32|64|128)$`)
	// Node.js and Chromium error constants.
	memoryConstant = regexp.MustCompile(`^ERR_[A-Z0-9_]+$`)
	// A Go subtest keeps its path: TestInvoice/refund isn't TestInvoice/tax.
	memoryTest     = regexp.MustCompile(`^[Tt]est[A-Z0-9_]\w*(?:/[\w\-.#]+)*$`)
	memoryTestWord = regexp.MustCompile(`^Test[A-Z0-9_]\w*$`)
	memoryWant     = regexp.MustCompile(`(?i)\bwant[ \t]+-?[0-9]+(?:\.[0-9]+)?\b`)
	// Verbose go test output also names the tests that started or passed.
	memoryGoStatus = regexp.MustCompile(`(?m)^[ \t]*(?:=== (?:RUN|PAUSE|CONT|NAME)|--- (?:PASS|SKIP):)[^\n]*$`)
	memoryHTTP     = regexp.MustCompile(`(?i)\b(?:https?(?:/[0-9.]+)?|status(?:[ _]code)?)[ \t]*[:=]?[ \t]*([1-5][0-9]{2})\b|` +
		`\b([1-5][0-9]{2})[ \t]+(?:bad request|unauthorized|forbidden|not found|method not allowed|conflict|gone|` +
		`too many requests|internal server error|bad gateway|service unavailable|gateway timeout)\b`)
	memoryErrno = map[string]bool{}
)

func init() {
	for name := range strings.FieldsSeq(`E2BIG EACCES EADDRINUSE EADDRNOTAVAIL EAGAIN EAI_AGAIN EBADF EBUSY ECANCELED
		ECHILD ECONNABORTED ECONNREFUSED ECONNRESET EDEADLK EDQUOT EEXIST EFAULT EFBIG EHOSTDOWN EHOSTUNREACH EINTR
		EINVAL EIO EISDIR ELOOP EMFILE EMLINK EMSGSIZE ENAMETOOLONG ENETDOWN ENETUNREACH ENFILE ENOBUFS ENODEV ENOENT
		ENOEXEC ENOMEM ENOSPC ENOSYS ENOTCONN ENOTDIR ENOTEMPTY ENOTFOUND ENOTSOCK ENOTSUP ENOTTY ENXIO EPERM EPIPE
		EPROTO ERANGE EROFS ESPIPE ESRCH ETIMEDOUT ETXTBSY EXDEV`) {
		memoryErrno[name] = true
	}
}

// Codes and test names identify a diagnostic. Names are words that look
// like a package, module or symbol, such as psycopg2 or billing-core.
type memoryDiagnostic struct {
	codes, tests, words, names map[string]bool
	terms                      []string
}

func parseMemoryDiagnostic(text string) memoryDiagnostic {
	if strings.Contains(text, "\x1b") {
		text = memoryANSI.ReplaceAllString(text, "")
	}
	text = memoryGoStatus.ReplaceAllString(text, "")
	d := memoryDiagnostic{codes: map[string]bool{}, tests: map[string]bool{}, words: map[string]bool{}, names: map[string]bool{}}
	words := []string{}
	code := func(key, term string) {
		if !d.codes[key] {
			d.codes[key] = true
			d.terms = append(d.terms, term)
		}
	}
	test := func(name string) {
		if !d.tests[name] {
			d.tests[name] = true
			d.terms = append(d.terms, name)
		}
	}
	for _, m := range memoryHTTP.FindAllStringSubmatch(text, -1) {
		status := cmp.Or(m[1], m[2])
		code("http "+status, "HTTP "+status)
	}
	for chunk := range strings.FieldsFuncSeq(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !strings.ContainsRune("_-/.#", r)
	}) {
		chunk = strings.Trim(chunk, "-/.#")
		if memoryTest.MatchString(chunk) {
			test(chunk)
			continue
		}
		for token := range strings.FieldsFuncSeq(chunk, func(r rune) bool { return strings.ContainsRune("/.#", r) }) {
			token = strings.Trim(token, "-")
			key := strings.ToLower(token)
			switch key {
			case "amd64", "x64", "x86", "x86_64", "i386", "i686", "arm64", "aarch64", "loong64",
				"mips64", "mips64le", "ppc64", "ppc64le", "riscv64", "s390x", "wasm32", "wasm64", "win32", "win64":
				continue
			}
			switch {
			case memoryErrno[token] || memoryConstant.MatchString(token) ||
				memoryCode.MatchString(token) && !memoryType.MatchString(token):
				code(key, token)
			case memoryTestWord.MatchString(token):
				test(token)
			case !d.words[key] && memoryKeyword(key):
				d.words[key] = true
				words = append(words, token)
				if memoryName(token) {
					d.names[key] = true
				}
			}
		}
	}
	// A failing subtest also fails its parent. Keep only the subtest.
	for name := range d.tests {
		for other := range d.tests {
			if strings.HasPrefix(other, name+"/") {
				delete(d.tests, name)
				d.terms = slices.DeleteFunc(d.terms, func(term string) bool { return term == name })
				break
			}
		}
	}
	// Keep the viewer summary focused on the diagnostic, not paths and
	// boilerplate from the surrounding command output.
	if len(d.terms) == 0 {
		d.terms = words
	} else if len(d.tests) > 0 {
		if want := memoryWant.FindString(text); want != "" {
			d.terms = append(d.terms, want)
			d.words[strings.ToLower(want)] = true
		}
	}
	return d
}

func memoryKeyword(word string) bool {
	switch word {
	case "and", "are", "for", "from", "has", "not", "that", "the", "this", "was", "when", "with",
		"build", "command", "error", "errors", "exit", "fail", "failed", "fails", "failure", "file",
		"found", "got", "make", "run", "running", "status", "test", "tests", "want":
		return false
	}
	return utf8.RuneCountInString(word) >= 3 && strings.ContainsFunc(word, unicode.IsLetter)
}

func memoryName(word string) bool {
	if strings.ContainsFunc(word, func(r rune) bool { return unicode.IsNumber(r) || r == '_' || r == '-' }) {
		return true
	}
	var previous rune
	for _, r := range word {
		if unicode.IsLower(previous) && unicode.IsUpper(r) {
			return true
		}
		previous = r
	}
	return false
}

func (q memoryDiagnostic) match(problem memoryDiagnostic) (identifiers, words int) {
	// Matching prose cannot override a conflicting code or test name. A
	// query that names another test also describes another failure.
	for _, ids := range [][2]map[string]bool{{q.codes, problem.codes}, {q.tests, problem.tests}} {
		if len(ids[0]) > 0 && len(ids[1]) > 0 {
			if !maps.Equal(ids[0], ids[1]) {
				return 0, 0
			}
			identifiers += len(ids[0])
		}
	}
	if identifiers == 0 && len(q.codes)+len(q.tests) > 0 {
		return 0, 0
	}
	// A generic code, such as a missing module, still needs the same module.
	for name := range problem.names {
		if !q.words[name] {
			return 0, 0
		}
	}
	for word := range problem.words {
		if q.words[word] {
			words++
		}
	}
	return identifiers, words
}
