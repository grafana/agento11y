package local

import (
	"encoding/json"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
)

// A note in plugins/pi applies to plugins/pi and its children in linked
// worktrees. Never equate two clones by their remote URL or repository name.
func memoryProject(dir string) string {
	root, repo := memoryRepository(dir)
	return memoryProjectKey(root, repo, dir)
}

func memoryRepository(dir string) (root, repo string) {
	root, common := memoryWorktree(dir)
	if common == "" {
		return "", ""
	}
	// A different repository can take over the same .git path.
	id := memoryDirectoryID(common)
	if id == "" {
		return "", ""
	}
	return root, common + "\x00" + id
}

func memoryProjectKey(root, repo, dir string) string {
	if root == "" || repo == "" {
		return ""
	}
	rel, err := filepath.Rel(root, dir)
	if err != nil || !filepath.IsLocal(rel) {
		return ""
	}
	return memoryDigest(repo + "\x00" + rel)
}

func memorySearchScope(dir string) (string, []any) {
	root, repo := memoryRepository(dir)
	var dirs, projects []any
	for {
		dirs = append(dirs, dir)
		if key := memoryProjectKey(root, repo, dir); key != "" {
			projects = append(projects, key)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	// Never broaden an old note that the user approved for a single directory.
	scope := `(p.scope IS NULL AND n.directory IN (` + strings.Repeat("?,", len(dirs)-1) + `?))`
	if len(projects) > 0 {
		scope = `(` + scope + ` OR p.scope IN (` + strings.Repeat("?,", len(projects)-1) + `?))`
	}
	return scope, append(dirs, projects...)
}

// Query text is data, never FTS operators. Keep short project terms like Go,
// CI and PR. Limit the expression size even for a whole pasted build log.
func memorySearchTerms(query string) []string {
	var terms []string
	seen := map[string]bool{}
	for token := range strings.FieldsFuncSeq(query, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	}) {
		term := strings.ToLower(token)
		switch term {
		case "a", "an", "and", "are", "can", "could", "did", "do", "does", "for", "how", "i", "in", "is", "it", "of", "on", "or", "should", "the", "this", "to", "was", "we", "what", "when", "where", "which", "why", "with", "would":
			continue
		}
		if !seen[term] {
			seen[term] = true
			terms = append(terms, token)
			if len(terms) == 64 {
				break
			}
		}
	}
	return terms
}

func (tx memoryTx) search(dir, query string, viewer bool) ([]memoryNote, []string, int, error) {
	scope, args := memorySearchScope(dir)
	from := `memory_note n LEFT JOIN memory_project p ON p.note=n.id`
	where := scope + ` AND n.status='saved' AND n.expires_at>?`
	args = append(args, tx.now)
	var searched int
	if viewer {
		if err := tx.QueryRow(`SELECT count(*) FROM `+from+` WHERE `+where, args...).Scan(&searched); err != nil {
			return nil, nil, 0, err
		}
	}
	terms := memorySearchTerms(query)
	if len(terms) == 0 {
		return []memoryNote{}, terms, searched, nil
	}
	// A named test in a long log is also a useful query on its own. Keep the
	// subtest path together so two siblings don't match just their parent.
	tests := slices.Sorted(maps.Keys(parseMemoryDiagnostic(query).tests))
	termsAndTests := slices.Concat(terms, tests[:min(len(tests), 32)])
	encoded, err := json.Marshal(termsAndTests)
	if err != nil {
		return nil, nil, 0, err
	}
	// A two-word query needs both words. In a short keyword search, an
	// acronym and one more term can identify a broader convention (e.g.
	// "frontend CI" within "billing frontend CI jobs"). Don't relax logs.
	required := len(terms) - min(2, 2*len(terms)/5)
	short := len(terms) <= 5 && !strings.ContainsAny(query, "\n\t")
	args = append([]any{string(encoded)}, args...)
	rows, err := tx.Query(`SELECT n.id FROM json_each(?) q CROSS JOIN memory_text
		JOIN memory_note n ON n.rowid=memory_text.rowid LEFT JOIN memory_project p ON p.note=n.id
		WHERE `+where+` AND memory_text MATCH '"'||q.value||'"'
		GROUP BY n.id HAVING count(*)>=? OR max(q.key)>=?
			OR (? AND count(*)>=2 AND max(length(q.value) BETWEEN 2 AND 8 AND q.value NOT GLOB '*[^A-Z]*'))
		ORDER BY count(*) DESC, sum(memory_text.rank), n.directory=? DESC, n.updated_at DESC, n.rowid DESC LIMIT 3`,
		append(args, required, len(terms), short, dir)...)
	if err != nil {
		return nil, nil, 0, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, nil, 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, 0, err
	}
	notes := make([]memoryNote, len(ids))
	for i, id := range ids {
		notes[i], err = tx.note(id)
		if err != nil {
			return nil, nil, 0, err
		}
	}
	if viewer {
		err = tx.retrievals(notes, false)
	}
	return notes, terms, searched, err
}
