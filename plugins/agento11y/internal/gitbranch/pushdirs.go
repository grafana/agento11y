package gitbranch

import (
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// A word is one shell word split into parts: literal text, and `$NAME` or
// `${NAME}` references that expand from assignments earlier in the same
// command. dynamic marks a word with a command substitution or another
// expansion that cannot be known without running the command.
type word struct {
	parts   []wordPart
	dynamic bool
	// lead marks a word that starts with an expansion, so it could expand
	// to an option.
	lead bool
}

type wordPart struct {
	text  string
	isVar bool
}

// A segment is one simple command. open and close mark a subshell
// boundary, where a `cd` inside the parentheses stops applying.
type segment struct {
	words       []word
	open, close bool
	// background marks a command a single `&` sends to the background, so
	// the shell moves on before it finishes.
	background bool
}

var varNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*`)

// pushCmd is one `git push` in a shell command: the absolute directory it
// runs in and the arguments after `push`.
type pushCmd struct {
	dir  string
	args []arg
	// background marks a push the command sent to the background with `&`,
	// so the command can return before the push finishes.
	background bool
}

// pushCommands returns the `git push` commands in command, in order and
// without duplicates. It follows `cd`, `pushd`, `popd`, subshells, `env -C`,
// `git -C` and plain variable assignments; a push whose directory depends on
// anything else is skipped, and so is one that GIT_DIR or `--git-dir` points
// at another repository.
func pushCommands(cwd, command string) []pushCmd {
	if !strings.Contains(command, "push") {
		return nil
	}
	cur := ""
	if filepath.IsAbs(cwd) {
		cur = filepath.Clean(cwd)
	}
	var (
		pushes []pushCmd
		seen   = map[string]bool{}
		// stack saves the directory, the pushd stack, the shell variables
		// and an exported GIT_DIR at each subshell boundary, because no
		// change to them leaves the subshell.
		stack []subshell
		// pushed is the `pushd` directory stack, which `popd` returns to.
		pushed []string
		vars   = map[string]string{}
		// gitDir is set once the shell exports GIT_DIR, which sends every
		// later git command to a repository other than its directory's.
		gitDir bool
	)
	for _, seg := range splitCommand(command) {
		switch {
		case seg.open:
			stack = append(stack, subshell{cur: cur, pushed: slices.Clone(pushed), vars: maps.Clone(vars), gitDir: gitDir})
			continue
		case seg.close:
			if n := len(stack); n > 0 {
				top := stack[n-1]
				cur, pushed, vars, gitDir, stack = top.cur, top.pushed, top.vars, top.gitDir, stack[:n-1]
			}
			continue
		}
		words := seg.words
		i := 0
		for i < len(words) && isAssignment(words[i]) {
			i++
		}
		// GIT_DIR in front of a command reaches only that command.
		prefixGitDir := slices.ContainsFunc(words[:i], setsGitDir)
		if i == len(words) {
			// A line of bare assignments sets shell variables, left to
			// right. Assignments in front of a command only reach that
			// command, so they are skipped.
			setVars(words, vars)
			continue
		}
		args, wrapped := commandArgs(words[i:], vars)
		if len(args) == 0 {
			continue
		}
		name := filepath.Base(args[0].text)
		if wrapped.external && name != "git" {
			// A builtin run as a program does not change this shell.
			continue
		}
		switch name {
		case "cd":
			cur = changeDir(cur, args[1:])
		case "pushd":
			if len(args) == 1 {
				// A bare pushd swaps the top two directories.
				cur, pushed = "", nil
				continue
			}
			pushed = append(pushed, cur)
			cur = changeDir(cur, args[1:])
		case "popd":
			if n := len(pushed); n > 0 {
				cur, pushed = pushed[n-1], pushed[:n-1]
			} else {
				cur = ""
			}
		case "export", "declare", "typeset", "local":
			varBuiltin(args, words[i+1:], vars)
			if exported, changed := gitDirExport(args, words[i:]); changed {
				gitDir = exported
			}
		case "unset":
			if slices.Contains(varBuiltin(args, nil, vars), "GIT_DIR") {
				gitDir = false
			}
		case "git":
			if gitDir || prefixGitDir || wrapped.gitDir {
				// The push reads another repository than the checkout at
				// its directory, so that checkout cannot confirm it.
				continue
			}
			base := cur
			for _, d := range wrapped.chdir {
				if !d.known {
					base = ""
					break
				}
				base = resolveDir(base, d.text)
			}
			dir, pushArgs, ok := gitPush(base, args[1:])
			if !ok {
				continue
			}
			pushArgs = resolveCurrentBranch(pushArgs, cur, dir)
			var b strings.Builder
			b.WriteString(dir)
			for _, a := range pushArgs {
				b.WriteString("\x00" + a.text)
				if !a.known {
					b.WriteString("\x00?")
				}
			}
			if key := b.String(); !seen[key] {
				seen[key] = true
				pushes = append(pushes, pushCmd{dir: dir, args: pushArgs, background: seg.background})
			}
		}
	}
	return pushes
}

// resolveCurrentBranch replaces currentBranchMarker in push arguments. The
// shell expands the substitution in its own directory, shell, which is not
// the push's directory after `git -C` or `env -C`. In the same directory the
// marker is HEAD; elsewhere it is the branch checked out in the shell's
// directory, or unknown when that cannot be read.
func resolveCurrentBranch(args []arg, shell, dir string) []arg {
	out := make([]arg, len(args))
	for i, a := range args {
		out[i] = a
		if !strings.Contains(a.text, currentBranchMarker) {
			continue
		}
		branch := "HEAD"
		if shell != dir {
			// openCheckout requires the directory to exist, so a missing
			// one cannot resolve to an ancestor checkout's branch.
			c, ok := openCheckout(shell)
			branch = ""
			if ok {
				branch = c.branch
			}
		}
		if branch == "" {
			out[i] = arg{}
			continue
		}
		out[i].text = strings.ReplaceAll(a.text, currentBranchMarker, branch)
	}
	return out
}

// subshell is the state a closing parenthesis restores.
type subshell struct {
	cur    string
	pushed []string
	vars   map[string]string
	gitDir bool
}

// arg is an expanded word. known is false when the word could not be
// expanded.
type arg struct {
	text  string
	known bool
	// maybeDryRun marks an unexpanded word that could expand to a dry-run
	// option.
	maybeDryRun bool
}

// mayBeDryRun reports whether an unexpanded word could expand to
// `--dry-run` or a short option cluster with `-n`. A word that starts with
// an expansion can, unless a literal `:` makes it a refspec such as
// `"$SHA:refs/heads/x"`. A word that starts with `-` can, unless its literal
// start settles it, as `--push-option=…` or `-o…` do.
func mayBeDryRun(w word) bool {
	if w.lead {
		return !slices.ContainsFunc(w.parts, func(p wordPart) bool {
			return !p.isVar && strings.Contains(p.text, ":")
		})
	}
	if len(w.parts) == 0 || !strings.HasPrefix(w.parts[0].text, "-") {
		return false
	}
	if w.dynamic {
		// A substitution leaves no part behind, so the literal text may
		// continue after it.
		return true
	}
	prefix := w.parts[0].text
	if strings.HasPrefix(prefix, "--") {
		name, _, hasValue := strings.Cut(prefix, "=")
		return !hasValue || name == "--dry-run"
	}
	for _, c := range prefix[1:] {
		switch c {
		case 'n':
			return true
		case 'o':
			return false // the rest of the word is -o's value
		}
	}
	return true
}

// wrapping is what the wrappers in front of a command change about it.
type wrapping struct {
	// chdir lists the directories `env -C` changes to, in order.
	chdir []arg
	// gitDir is set when `env` assigns GIT_DIR for the command.
	gitDir bool
	// external is set when a wrapper such as `env` or `timeout` runs the
	// command as a program, so a builtin such as `cd` cannot change this
	// shell.
	external bool
}

// commandArgs expands words and skips the wrappers agents put in front of
// git, such as `timeout 180` or `env FOO=bar`, and reports what they change.
func commandArgs(words []word, vars map[string]string) (args []arg, w wrapping) {
	args = make([]arg, 0, len(words))
	for _, word := range words {
		text, ok := expand(word, vars)
		args = append(args, arg{text: text, known: ok, maybeDryRun: !ok && mayBeDryRun(word)})
	}
	for len(args) > 0 && args[0].known {
		switch args[0].text {
		case "command", "time",
			// Shell keywords that start a command inside a loop or branch.
			"do", "then", "else", "elif", "if", "while", "until", "!", "{":
			args = args[1:]
		case "exec", "nohup":
			args, w.external = args[1:], true
		case "env":
			var ok, gitDir bool
			if args, w.chdir, gitDir, ok = envArgs(args[1:], w.chdir); !ok {
				return nil, wrapping{}
			}
			w.gitDir, w.external = w.gitDir || gitDir, true
		case "nice":
			args, w.external = skipOptions(args[1:], "-n", "--adjustment"), true
		case "timeout":
			args, w.external = skipOptions(args[1:], "-s", "--signal", "-k", "--kill-after"), true
			if len(args) > 0 {
				args = args[1:] // the duration
			}
		default:
			return args, w
		}
	}
	return args, w
}

// envArgs reads `env`'s options and assignments and returns the command it
// runs. `-C dir` and `--chdir dir` add to chdir. `-S` splits one argument
// into a new command line, which this parser does not follow, so ok is false.
// gitDir reports a GIT_DIR assignment, which points git at another
// repository.
func envArgs(args, chdir []arg) (rest, dirs []arg, gitDir, ok bool) {
	for len(args) > 0 && strings.HasPrefix(args[0].text, "-") {
		opt := args[0].text
		args = args[1:]
		switch {
		case opt == "-C" || opt == "--chdir":
			if len(args) == 0 {
				return nil, nil, false, false
			}
			chdir, args = append(chdir, args[0]), args[1:]
		case strings.HasPrefix(opt, "--chdir="):
			chdir = append(chdir, arg{text: strings.TrimPrefix(opt, "--chdir="), known: true})
		case opt == "-S" || opt == "--split-string" || strings.HasPrefix(opt, "--split-string="):
			return nil, nil, false, false
		case opt == "-u" || opt == "--unset":
			if len(args) > 0 {
				args = args[1:]
			}
		}
	}
	for len(args) > 0 && strings.Contains(args[0].text, "=") {
		gitDir = gitDir || strings.HasPrefix(args[0].text, "GIT_DIR=")
		args = args[1:]
	}
	return args, chdir, gitDir, true
}

// skipOptions drops leading options, and the value after any option in
// withValue.
func skipOptions(args []arg, withValue ...string) []arg {
	for len(args) > 0 && strings.HasPrefix(args[0].text, "-") {
		takesValue := false
		for _, opt := range withValue {
			takesValue = takesValue || args[0].text == opt
		}
		args = args[1:]
		if takesValue && len(args) > 0 {
			args = args[1:]
		}
	}
	return args
}

// changeDir applies `cd` or `pushd` to cur. A target it cannot expand, or
// `cd -`, leaves the directory unknown, so a later push without an absolute
// `git -C` is skipped.
func changeDir(cur string, args []arg) string {
	for len(args) > 0 && args[0].known && (args[0].text == "-L" || args[0].text == "-P" || args[0].text == "--") {
		args = args[1:]
	}
	if len(args) == 0 {
		home, err := userHomeDir()
		if err != nil {
			return ""
		}
		return filepath.Clean(home)
	}
	if !args[0].known || args[0].text == "-" {
		return ""
	}
	return resolveDir(cur, args[0].text)
}

// gitPush reads git's global options and reports the directory a
// `git ... push` runs in, after every `-C`, and the arguments after `push`.
// `--git-dir` sends the push to another repository than the checkout in that
// directory, so ok is false.
func gitPush(cur string, args []arg) (string, []arg, bool) {
	chdir, gitDir, pushArgs, ok := gitPushArgs(args)
	if !ok || gitDir {
		return "", nil, false
	}
	dir := cur
	for _, d := range chdir {
		if !d.known {
			return "", nil, false
		}
		dir = resolveDir(dir, d.text)
	}
	if dir == "" {
		return "", nil, false
	}
	return dir, pushArgs, true
}

// gitPushArgs reads git's global options in front of `push`: the `-C`
// directories in order, whether `--git-dir` names the repository, and the
// arguments after `push`. ok is false for any other subcommand, and for a
// word before it that cannot be expanded, other than a `-C` directory.
func gitPushArgs(args []arg) (chdir []arg, gitDir bool, pushArgs []arg, ok bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !a.known {
			return nil, false, nil, false
		}
		switch {
		case a.text == "-C":
			if i+1 >= len(args) {
				return nil, false, nil, false
			}
			i++
			chdir = append(chdir, args[i])
		case a.text == "--git-dir" || strings.HasPrefix(a.text, "--git-dir="):
			gitDir = true
			if a.text == "--git-dir" {
				i++
			}
		case a.text == "-c" || a.text == "--work-tree" || a.text == "--namespace":
			i++
		case strings.HasPrefix(a.text, "-"):
		default:
			if a.text != "push" {
				return nil, false, nil, false
			}
			return chdir, gitDir, args[i+1:], true
		}
	}
	return nil, false, nil, false
}

// pushOutputTrusted reports whether command's output can say what it
// pushed: the command runs a `git push`, and none of its pushes is a dry run,
// which prints the same ref lines without pushing anything. Output from a
// command that only mentions a push, such as `cat push.log`, names nothing
// the command did. The directory does not matter, because the output names
// the remote itself.
func pushOutputTrusted(command string) bool {
	pushes, dry := outputPushes(command, map[string]string{})
	return pushes && !dry
}

// outputPushes reports whether command runs a `git push`, and whether any of
// its pushes may be a dry run. It follows `bash -c`, `sh -c` and `eval`,
// whose argument is itself a command line; only `eval` sees this shell's
// variables. vars holds the shell variables set so far.
func outputPushes(command string, vars map[string]string) (pushes, dry bool) {
	if !strings.Contains(command, "push") {
		return false, false
	}
	// stack saves the shell variables at each subshell boundary.
	var stack []map[string]string
	for _, seg := range splitCommand(command) {
		switch {
		case seg.open:
			stack = append(stack, maps.Clone(vars))
			continue
		case seg.close:
			if n := len(stack); n > 0 {
				vars, stack = stack[n-1], stack[:n-1]
			}
			continue
		}
		words := seg.words
		i := 0
		for i < len(words) && isAssignment(words[i]) {
			i++
		}
		if i == len(words) {
			setVars(words, vars)
			continue
		}
		args, wrapped := commandArgs(words[i:], vars)
		if len(args) == 0 {
			continue
		}
		switch name := filepath.Base(args[0].text); {
		case wrapped.external && name != "git" && !slices.Contains(shells, name):
			// A builtin run as a program, `eval` included, does not
			// change this shell or run a command line.
			continue
		case name == "export" || name == "declare" || name == "typeset" || name == "local" || name == "unset":
			varBuiltin(args, words[i+1:], vars)
			continue
		}
		if inner, sameShell, ok := innerCommand(args); ok {
			innerVars := map[string]string{}
			if sameShell {
				innerVars = maps.Clone(vars)
			}
			innerPushes, innerDry := outputPushes(inner, innerVars)
			if innerDry {
				return true, true
			}
			pushes = pushes || innerPushes
			continue
		}
		if filepath.Base(args[0].text) != "git" {
			continue
		}
		_, _, pushArgs, ok := gitPushArgs(args[1:])
		if !ok {
			continue
		}
		if dryRun(pushArgs) {
			return true, true
		}
		pushes = true
	}
	return pushes, false
}

// shells are the shells whose `-c` argument innerCommand follows.
var shells = []string{"bash", "sh", "zsh", "dash", "ksh"}

// innerCommand returns the command line a `bash -c`, `sh -c` or `eval` runs,
// and whether it runs in this shell, as `eval` does.
func innerCommand(args []arg) (inner string, sameShell, ok bool) {
	switch name := filepath.Base(args[0].text); {
	case slices.Contains(shells, name):
		for i := 1; i < len(args); i++ {
			a := args[i]
			switch {
			case !a.known || !strings.HasPrefix(a.text, "-"):
				return "", false, false
			case a.text == "-o" || a.text == "+o":
				i++ // the option name, as in `-o pipefail`
			case !strings.HasPrefix(a.text, "--") && strings.Contains(a.text, "c"):
				// -c, also inside a cluster such as -lc or -ec.
				if i+1 < len(args) && args[i+1].known {
					return args[i+1].text, false, true
				}
				return "", false, false
			}
		}
	case name == "eval":
		parts := make([]string, 0, len(args)-1)
		for _, a := range args[1:] {
			if !a.known {
				return "", false, false
			}
			parts = append(parts, a.text)
		}
		return strings.Join(parts, " "), true, true
	}
	return "", false, false
}

// dryRun reports whether push arguments may ask for a dry run, `--dry-run`
// or `-n`, also inside a cluster such as `-nu`, or through a word that could
// expand to one, such as `$FLAGS` or `"$@"`.
func dryRun(args []arg) bool {
	for i := 0; i < len(args); i++ {
		text := args[i].text
		if !args[i].known {
			if args[i].maybeDryRun {
				return true
			}
			continue
		}
		if !strings.HasPrefix(text, "-") {
			continue
		}
		name, _, hasValue := strings.Cut(text, "=")
		switch {
		case text == "--":
			return false
		case name == "--dry-run":
			return true
		case name == "--repo" || name == "--push-option" || name == "--receive-pack" || name == "--exec":
			if !hasValue {
				i++
			}
		case !strings.HasPrefix(text, "--"):
			for j := 1; j < len(text); j++ {
				if text[j] == 'n' {
					return true
				}
				if text[j] == 'o' {
					// -o takes the rest of the word, or else the next word.
					if j == len(text)-1 {
						i++
					}
					break
				}
			}
		}
	}
	return false
}

// resolveDir joins target onto cur, expanding a leading `~`. A relative
// target against an unknown cur stays unknown.
func resolveDir(cur, target string) string {
	if target == "~" || strings.HasPrefix(target, "~/") {
		home, err := userHomeDir()
		if err != nil {
			return ""
		}
		target = filepath.Join(home, strings.TrimPrefix(target, "~"))
	}
	if filepath.IsAbs(target) {
		return filepath.Clean(target)
	}
	if cur == "" {
		return ""
	}
	return filepath.Join(cur, target)
}

// isAssignment reports whether w is `NAME=value`.
func isAssignment(w word) bool {
	if len(w.parts) == 0 || w.parts[0].isVar {
		return false
	}
	name, _, ok := strings.Cut(w.parts[0].text, "=")
	return ok && name != "" && varNameRe.FindString(name) == name
}

// gitDirExport reports whether an `export`, `declare`, `typeset` or `local`
// command changes whether GIT_DIR is exported, and to what. It names GIT_DIR
// by assigning it or by naming a variable set earlier. `export -n` and
// `+x` remove the export; the last three commands export only with -x.
func gitDirExport(args []arg, words []word) (exported, changed bool) {
	if !slices.ContainsFunc(words, setsGitDir) && !slices.ContainsFunc(args[1:], namesGitDir) {
		return false, false
	}
	isExport := args[0].text == "export"
	var minusN, minusX, plusX bool
	// Options come before the first name; `--` ends them.
	for _, a := range args[1:] {
		if !a.known || a.text == "--" || len(a.text) < 2 || (a.text[0] != '-' && a.text[0] != '+') {
			break
		}
		if strings.HasPrefix(a.text, "--") {
			continue
		}
		switch a.text[0] {
		case '-':
			minusN = minusN || strings.Contains(a.text, "n")
			minusX = minusX || strings.Contains(a.text, "x")
		case '+':
			plusX = plusX || strings.Contains(a.text, "x")
		}
	}
	switch {
	case isExport:
		return !minusN, true
	case plusX:
		return false, true
	case minusX:
		return true, true
	}
	return false, false
}

// namesGitDir reports whether a is the bare name GIT_DIR.
func namesGitDir(a arg) bool {
	return a.known && a.text == "GIT_DIR"
}

// setsGitDir reports whether w assigns GIT_DIR.
func setsGitDir(w word) bool {
	return len(w.parts) > 0 && !w.parts[0].isVar && strings.HasPrefix(w.parts[0].text, "GIT_DIR=")
}

// assignment splits an isAssignment word into its name and expanded value.
// value is nil when it cannot be expanded, so the variable becomes unknown.
func assignment(w word, vars map[string]string) (string, *string) {
	name, rest, _ := strings.Cut(w.parts[0].text, "=")
	value := word{parts: append([]wordPart{{text: rest}}, w.parts[1:]...), dynamic: w.dynamic}
	text, known := expand(value, vars)
	if !known {
		return name, nil
	}
	return name, &text
}

// varBuiltin applies a builtin that sets or removes shell variables to
// vars: the assignments among words after `export`, `declare`, `typeset` or
// `local`, which set variables as bare assignments do, or the names after
// `unset`, which it returns. `unset -f` removes functions, not variables,
// and an `unset` operand it cannot expand forgets every variable.
func varBuiltin(args []arg, words []word, vars map[string]string) (unset []string) {
	if args[0].text != "unset" {
		for _, w := range words {
			if isAssignment(w) {
				setVars([]word{w}, vars)
			}
		}
		return nil
	}
	var unknown bool
	for _, a := range args[1:] {
		switch {
		case !a.known:
			unknown = true
		case strings.HasPrefix(a.text, "-"):
			if strings.Contains(a.text, "f") {
				return nil
			}
		default:
			delete(vars, a.text)
			unset = append(unset, a.text)
		}
	}
	if unknown {
		// An operand that cannot be expanded can name any variable.
		clear(vars)
	}
	return unset
}

// setVars applies a line of bare assignments to vars, left to right.
func setVars(words []word, vars map[string]string) {
	for _, w := range words {
		name, value := assignment(w, vars)
		if value == nil {
			delete(vars, name)
		} else {
			vars[name] = *value
		}
	}
}

func expand(w word, vars map[string]string) (string, bool) {
	if w.dynamic {
		return "", false
	}
	var b strings.Builder
	for _, p := range w.parts {
		if !p.isVar {
			b.WriteString(p.text)
			continue
		}
		v, ok := vars[p.text]
		if !ok {
			return "", false
		}
		b.WriteString(v)
	}
	return b.String(), true
}

// splitCommand splits a shell command into simple commands at `;`, `&`,
// `|`, `&&`, `||`, newlines and parentheses. It understands quotes,
// backslash escapes, comments and here-documents, which agents use for
// commit messages: a here-document body is skipped, so an apostrophe in
// it cannot swallow a later `git push`. It is not a full shell parser; it
// only has to find the words around `cd` and `git`.
func splitCommand(src string) []segment {
	s := &splitter{src: src}
	for s.i < len(src) {
		s.step()
	}
	s.endSegment()
	return s.segs
}

type splitter struct {
	src   string
	i     int
	segs  []segment
	words []word
	cur   word
	// inWord is set once the current word has any content, so an empty
	// quoted string still counts as a word.
	inWord bool
	// heredocs lists the delimiters of here-documents whose bodies start
	// after the current line; pendingHeredoc marks that the next word is one.
	heredocs       []string
	pendingHeredoc bool
	// listStart is the index in segs where the current list began: the
	// commands a trailing `&` sends to the background together. listStarts
	// saves the enclosing list's start at each open parenthesis.
	listStart  int
	listStarts []int
}

// step consumes one token starting at s.i.
func (s *splitter) step() {
	src, c := s.src, s.src[s.i]
	switch {
	case c == '\\':
		if s.i+1 < len(src) && src[s.i+1] != '\n' {
			s.add(src[s.i+1:s.i+2], false)
		}
		s.i += 2
	case c == '\'':
		end := strings.IndexByte(src[s.i+1:], '\'')
		if end < 0 {
			s.add(src[s.i+1:], false)
			s.i = len(src)
			return
		}
		s.add(src[s.i+1:s.i+1+end], false)
		s.i += end + 2
	case c == '"':
		s.doubleQuoted()
	case c == '$':
		s.dollar()
	case c == '`':
		s.backtick()
	case c == '#' && !s.inWord:
		for s.i < len(src) && src[s.i] != '\n' {
			s.i++
		}
	case c == '\n':
		s.endSegment()
		// A line ending in `&&`, `||` or `|` continues the same list.
		if line := strings.TrimRight(src[:s.i], " \t\r"); !strings.HasSuffix(line, "&&") && !strings.HasSuffix(line, "|") {
			s.listStart = len(s.segs)
		}
		s.i++
		for _, delim := range s.heredocs {
			s.i = skipHeredoc(src, s.i, delim)
		}
		s.heredocs = nil
	case c == ' ' || c == '\t' || c == '\r':
		s.endWord()
		s.i++
	case strings.HasPrefix(src[s.i:], "<<<"):
		// A here-string feeds the next word as input; it has no body.
		s.endWord()
		s.i += 3
	case strings.HasPrefix(src[s.i:], "<<"):
		s.endWord()
		s.i += 2
		if s.i < len(src) && src[s.i] == '-' {
			s.i++
		}
		s.pendingHeredoc = true
	case c == '&' && s.i > 0 && (src[s.i-1] == '>' || src[s.i-1] == '<'),
		c == '&' && s.i+1 < len(src) && src[s.i+1] == '>':
		// `2>&1`, `<&3` and `&>file` redirect; they do not end the command.
		s.add("&", false)
		s.i++
	case c == '&' && !strings.HasPrefix(src[s.i:], "&&") && (s.i == 0 || (src[s.i-1] != '&' && src[s.i-1] != '|')):
		// A single `&` backgrounds the whole list before it: a pipeline, an
		// `&&` or `||` chain, or a subshell. `|&` is a pipe, not this.
		s.endSegment()
		for i := s.listStart; i < len(s.segs); i++ {
			s.segs[i].background = true
		}
		s.listStart = len(s.segs)
		s.i++
	case c == ';':
		s.endSegment()
		s.listStart = len(s.segs)
		s.i++
	case c == '&' || c == '|':
		s.endSegment()
		s.i++
	case strings.HasPrefix(src[s.i:], "(("):
		// An arithmetic command, alone or in `for (( … ))`, is no
		// subshell and runs nothing this parser follows.
		s.endSegment()
		s.i = skipBalanced(src, s.i)
	case c == '(':
		s.endSegment()
		s.segs = append(s.segs, segment{open: true})
		s.listStarts = append(s.listStarts, s.listStart)
		s.listStart = len(s.segs)
		s.i++
	case c == ')':
		s.endSegment()
		s.segs = append(s.segs, segment{close: true})
		if n := len(s.listStarts); n > 0 {
			s.listStart, s.listStarts = s.listStarts[n-1], s.listStarts[:n-1]
		}
		s.i++
	default:
		s.add(src[s.i:s.i+1], false)
		s.i++
	}
}

// doubleQuoted consumes a double-quoted string, where `$` and backticks
// still expand.
func (s *splitter) doubleQuoted() {
	src := s.src
	s.i++
	s.inWord = true
	for s.i < len(src) && src[s.i] != '"' {
		switch {
		case src[s.i] == '\\' && s.i+1 < len(src) && strings.IndexByte("\"\\$`\n", src[s.i+1]) >= 0:
			if src[s.i+1] != '\n' {
				s.add(src[s.i+1:s.i+2], false)
			}
			s.i += 2
		case src[s.i] == '$':
			s.dollar()
		case src[s.i] == '`':
			s.backtick()
		default:
			s.add(src[s.i:s.i+1], false)
			s.i++
		}
	}
	s.i++
}

// dollar consumes an expansion at s.src[s.i] == '$'. `$NAME` and `${NAME}`
// become variable parts; anything else makes the word dynamic.
func (s *splitter) dollar() {
	src, i := s.src, s.i
	if i+1 >= len(src) {
		s.add("$", false)
		s.i = i + 1
		return
	}
	switch c := src[i+1]; {
	case c == '{':
		end := strings.IndexByte(src[i:], '}')
		if end < 0 {
			s.markDynamic()
			s.i = len(src)
			return
		}
		if name := src[i+2 : i+end]; name != "" && varNameRe.FindString(name) == name {
			s.add(name, true)
		} else {
			s.markDynamic()
		}
		s.i = i + end + 1
	case c == '(':
		end := skipBalanced(src, i+1)
		s.substitution(src[i+2 : max(i+2, end-1)])
		s.i = end
	default:
		if name := varNameRe.FindString(src[i+1:]); name != "" {
			s.add(name, true)
			s.i = i + 1 + len(name)
			return
		}
		// $1, $?, $$ and friends.
		s.markDynamic()
		s.i = i + 2
	}
}

// backtick consumes a backtick command substitution.
func (s *splitter) backtick() {
	end := strings.IndexByte(s.src[s.i+1:], '`')
	if end < 0 {
		s.markDynamic()
		s.i = len(s.src)
		return
	}
	s.substitution(s.src[s.i+1 : s.i+1+end])
	s.i += end + 2
}

// currentBranchRe matches the command substitutions agents use to name the
// checked out branch, as in `git push origin "$(git branch --show-current)"`.
var currentBranchRe = regexp.MustCompile(`^\s*git\s+(branch\s+--show-current|rev-parse\s+--abbrev-ref\s+HEAD|symbolic-ref\s+--short\s+HEAD)\s*$`)

// currentBranchMarker stands for a substitution that names the shell's
// checked out branch. pushCommands replaces it once it knows both the
// directory the shell expanded it in and the one the push runs in.
const currentBranchMarker = "\x00current-branch\x00"

// substitution adds a command substitution to the current word. One that
// names the checked out branch becomes currentBranchMarker; any other makes
// the word dynamic.
func (s *splitter) substitution(inner string) {
	if currentBranchRe.MatchString(inner) {
		s.add(currentBranchMarker, false)
		return
	}
	s.markDynamic()
}

func (s *splitter) add(text string, isVar bool) {
	s.inWord = true
	n := len(s.cur.parts)
	if n == 0 && isVar {
		s.cur.lead = true
	}
	if !isVar && n > 0 && !s.cur.parts[n-1].isVar {
		s.cur.parts[n-1].text += text
		return
	}
	s.cur.parts = append(s.cur.parts, wordPart{text: text, isVar: isVar})
}

func (s *splitter) markDynamic() {
	if len(s.cur.parts) == 0 {
		s.cur.lead = true
	}
	s.cur.dynamic, s.inWord = true, true
}

func (s *splitter) endWord() {
	if s.inWord {
		if s.pendingHeredoc {
			s.heredocs = append(s.heredocs, heredocDelimiter(s.cur))
			s.pendingHeredoc = false
		} else {
			s.words = append(s.words, s.cur)
		}
	}
	s.cur, s.inWord = word{}, false
}

func (s *splitter) endSegment() {
	s.endWord()
	if len(s.words) > 0 {
		s.segs = append(s.segs, segment{words: s.words})
	}
	s.words = nil
}

// heredocDelimiter returns the delimiter word of `<<EOF`, `<<'EOF'` or
// `<<"EOF"`, with its quotes already removed by the word splitter.
func heredocDelimiter(w word) string {
	var b strings.Builder
	for _, p := range w.parts {
		if p.isVar {
			b.WriteString("$" + p.text)
			continue
		}
		b.WriteString(p.text)
	}
	return b.String()
}

// skipHeredoc returns the index just past the line that closes a
// here-document starting at i. Leading tabs are allowed, for `<<-`.
func skipHeredoc(src string, i int, delim string) int {
	for i < len(src) {
		end := strings.IndexByte(src[i:], '\n')
		line := src[i:]
		next := len(src)
		if end >= 0 {
			line, next = src[i:i+end], i+end+1
		}
		if strings.TrimLeft(strings.TrimRight(line, "\r"), "\t") == delim {
			return next
		}
		i = next
	}
	return i
}

// skipBalanced returns the index after the parenthesis that closes the one
// at src[open].
func skipBalanced(src string, open int) int {
	depth := 0
	for i := open; i < len(src); i++ {
		switch src[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return len(src)
}
