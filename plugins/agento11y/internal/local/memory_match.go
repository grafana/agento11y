package local

import (
	"cmp"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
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

// matchMemories takes unexpired notes and a directory from memoryDirectory.
// Only the viewer's explicit all-directories search may pass "".
func matchMemories(notes []memoryNote, directory, query string) (matches []memoryNote, terms []string, searched int) {
	q := parseMemoryDiagnostic(query)
	matches = []memoryNote{}
	distance := map[string]int{}
	if directory != "" {
		if !filepath.IsAbs(directory) || filepath.Clean(directory) != directory {
			return matches, q.terms, 0
		}
		for dir := directory; ; dir = filepath.Dir(dir) {
			distance[dir] = len(distance)
			if filepath.Dir(dir) == dir {
				break
			}
		}
	}

	type candidate struct {
		note                         *memoryNote
		identifiers, words, distance int
	}
	var ranked []candidate
	for i := range notes {
		note := &notes[i]
		depth, scoped := distance[note.Directory]
		if note.Status != "saved" || (directory != "" && !scoped) {
			continue
		}
		searched++
		// A diagnostic mentioned only in the instructions isn't the problem solved.
		ids, words := q.match(parseMemoryDiagnostic(note.Problem))
		if ids > 0 || words >= 2 {
			ranked = append(ranked, candidate{note, ids, words, depth})
		}
	}
	slices.SortFunc(ranked, func(a, b candidate) int {
		return cmp.Or(cmp.Compare(b.identifiers, a.identifiers), cmp.Compare(b.words, a.words),
			cmp.Compare(a.distance, b.distance), b.note.UpdatedAt.Compare(a.note.UpdatedAt), strings.Compare(a.note.ID, b.note.ID))
	})
	for _, c := range ranked[:min(3, len(ranked))] {
		matches = append(matches, *c.note)
	}
	return matches, q.terms, searched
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
