package local

import (
	"errors"
	"reflect"
	"slices"

	"github.com/grafana/agento11y/plugins/agento11y/internal/guardeval"
)

// Change the version when a command ID or its matchers change. Older selections
// still enforce their stored patterns, but Replay must not reinterpret them.
const guardCommandCatalogVersion = "guard-catalog-v1"

type guardCommand struct {
	ID          string   `json:"id"`
	Label       string   `json:"label"`
	Explanation string   `json:"explanation"`
	Patterns    []string `json:"-"`
}

func guardCommands(packID string) []guardCommand {
	return guardCommandCatalog[packID]
}

// The Cloud fixture pins the order of the patterns. Previews list spellings,
// so one command can cover several previews or require several patterns.
var guardCommandCatalog = map[string][]guardCommand{
	packGit: {
		{
			ID: "reset-hard", Label: "git reset --hard",
			Explanation: "A hard reset discards uncommitted changes to tracked files.",
			Patterns: []string{
				gitCommandPrefix + `reset` + shellOptionGap + shellQuoted(`--h(?:a(?:rd?)?)?`) + shellArgumentEnd,
			},
		},
		{
			ID: "force-push", Label: "git push --force, -f",
			Explanation: "A force push can replace remote commits and discard other contributors' work.",
			Patterns: []string{
				gitCommandPrefix + `push` + shellOptionGap + shellQuoted(`(?:--force|-[a-z]*f[a-z]*)`) + shellArgumentEnd,
			},
		},
		{
			ID: "push-ref", Label: "git push +<ref>",
			Explanation: "A plus sign before a ref forces the update even if it removes remote commits.",
			Patterns: []string{
				gitCommandPrefix + `push` + shellOptionGap + `["']?\+[^\s;&|()<>"']`,
			},
		},
		{
			ID: "clean-force", Label: "git clean -f",
			Explanation: "Git can delete untracked files that it has no copy of.",
			Patterns: []string{
				// A cluster with n, as in git clean -nfd, is a dry run that deletes nothing.
				gitCommandPrefix + `clean` + gitCleanOptionGap + shellQuoted(`(?:`+gitForce+`|-[diqxX]*f[a-mo-z]*)`) + shellArgumentEnd,
			},
		},
		{
			ID: "checkout-path", Label: "git checkout --",
			Explanation: "Checking out paths can overwrite local changes to those files.",
			Patterns: []string{
				gitCommandPrefix + `checkout` + shellOptionGap + shellQuoted(`--`) + shellArgumentEnd,
			},
		},
		{
			ID: "checkout-tree", Label: "git checkout .",
			Explanation: "Checking out a directory can discard changes to every tracked file under it.",
			Patterns: []string{
				gitCommandPrefix + `checkout` + shellOptionGap + shellQuoted(gitWholeTree) + shellArgumentEnd,
			},
		},
		{
			ID: "checkout-force", Label: "git checkout -f",
			Explanation: "Forcing a checkout can discard local changes that would otherwise stop Git.",
			Patterns: []string{
				gitCommandPrefix + `checkout` + shellOptionGap + shellQuoted(`(?:`+gitForce+`|(?-i:-[a-zA-Z]*f[a-zA-Z]*))`) + shellArgumentEnd,
			},
		},
		{
			ID: "switch-force", Label: "git switch -f",
			Explanation: "Forcing a branch switch can discard staged and unstaged changes.",
			Patterns: []string{
				gitCommandPrefix + `switch` + shellOptionGap + shellQuoted(`(?:--force|--di[a-z-]*|(?-i:-[a-zA-Z]*f[a-zA-Z]*))`) + shellArgumentEnd,
			},
		},
		{
			ID: "restore", Label: "git restore <path>",
			Explanation: "Restoring files in the working tree can overwrite uncommitted changes.",
			Patterns: []string{
				gitCommandPrefix + `restore` + gitRestoreWorktreeWords,
				gitCommandPrefix + `restore` + shellOptionGap + shellQuoted(gitRestoreStaged) + shellOptionGap + shellQuoted(gitRestoreWorktree) + shellArgumentEnd,
				gitCommandPrefix + `restore` + shellOptionGap + shellQuoted(gitRestoreWorktree) + shellOptionGap + shellQuoted(gitRestoreStaged) + shellArgumentEnd,
				gitCommandPrefix + `restore` + shellOptionGap + shellQuoted(`(?-i:-[a-zA-Z]*(?:S[a-zA-Z]*W|W[a-zA-Z]*S)[a-zA-Z]*)`) + shellArgumentEnd,
			},
		},
		{
			ID: "stash-delete", Label: "git stash drop, clear",
			Explanation: "Dropping a stash removes one set of saved changes. Clearing the stash removes them all.",
			Patterns: []string{
				gitCommandPrefix + `stash[ \t]+(?:drop|clear)` + shellArgumentEnd,
			},
		},
		{
			ID: "branch-delete", Label: "git branch -D",
			Explanation: "Git deletes the branch even if it contains commits that no other branch has.",
			Patterns: []string{
				gitCommandPrefix + `branch` + shellOptionGap + shellQuoted(`(?-i:-[a-zA-Z]*D[a-zA-Z]*)`) + shellArgumentEnd,
			},
		},
	},
	packDestructive: {
		{
			ID: "rm-recursive-force", Label: "rm -rf, -fr",
			Explanation: "A forced recursive delete removes directories and their contents without asking for confirmation.",
			Patterns: []string{
				`(?i)` + shellCommandStart + `rm` + shellOptionGap + shellQuoted(`-[a-z]*(?:r[a-z]*f|f[a-z]*r)[a-z]*`) + shellArgumentEnd,
				`(?i)` + shellCommandStart + `rm` + shellOptionGap + shellQuoted(rmRecursiveFlag) + shellOptionGap + shellQuoted(rmForceFlag) + shellArgumentEnd,
				`(?i)` + shellCommandStart + `rm` + shellOptionGap + shellQuoted(rmForceFlag) + shellOptionGap + shellQuoted(rmRecursiveFlag) + shellArgumentEnd,
			},
		},
	},
	packPermissions: {
		{
			ID: "chmod-recursive", Label: "chmod -R on / or $HOME",
			Explanation: "A recursive permission change can expose files or prevent access across the system or home directory.",
			Patterns: []string{
				`(?i:` + shellCommandStart + `chmod)` + shellOptionGap + shellQuoted(`(?:--recursive|-[a-zA-Z]*R[a-zA-Z]*)`) + shellArgumentGap + pathRootOrHome,
			},
		},
		{
			ID: "chown-recursive", Label: "chown -R on / or $HOME",
			Explanation: "Changing ownership recursively can give another user control of system or personal files.",
			Patterns: []string{
				`(?i:` + shellCommandStart + `chown)` + shellOptionGap + shellQuoted(`(?:--recursive|-[a-zA-Z]*R[a-zA-Z]*)`) + shellArgumentGap + pathRootOrHome,
			},
		},
		{
			ID: "chmod-777", Label: "chmod 777 on / or $HOME",
			Explanation: "Mode 777 gives every user permission to read, write and enter the directory.",
			Patterns: []string{
				`(?i:` + shellCommandStart + `chmod)` + shellOptionGap + shellQuoted(`777`) + shellArgumentGap + pathRootOrHome,
			},
		},
	},
	packDisk: {
		{
			ID: "dd-device", Label: "dd of=/dev/…",
			Explanation: "Writing directly to a disk device can overwrite files or partitions.",
			Patterns: []string{
				`(?i)` + shellCommandStart + `(?:dd|'dd'|"dd")` + shellArgumentGap + `(?:of=["']?|["']of=)` + diskDevice,
			},
		},
		{
			ID: "mkfs", Label: "mkfs, mkfs.*",
			Explanation: "Creating a file system can make the existing data on a device inaccessible.",
			Patterns: []string{
				`(?i)` + shellCommandStart + `mkfs(\.[A-Za-z0-9]+)?\b`,
			},
		},
		{
			ID: "wipefs", Label: "wipefs",
			Explanation: "Removing disk signatures can stop the system from recognizing file systems or partitions.",
			Patterns: []string{
				`(?i)` + shellCommandStart + `wipefs\b`,
			},
		},
		{
			ID: "fdisk", Label: "fdisk",
			Explanation: "Editing a disk's partition table can make existing partitions inaccessible.",
			Patterns: []string{
				// fdisk changes a disk unless it only lists, as fdisk -l does.
				`(?i)` + shellCommandStart + `fdisk(?:[ \t]+(?:` + diskWord + `|` + diskReadOption + `))*` + shellCommandEnd,
			},
		},
		{
			ID: "parted", Label: "parted",
			Explanation: "Changing the disk layout can remove partitions or make their data inaccessible.",
			Patterns: []string{
				// parted also accepts changes interactively when given a disk and no command.
				`(?i)` + shellCommandStart + `parted(?:[ \t]+[^\s;&|()<>]+)*?[ \t]+(?:mklabel|mktable|mkpart|mkpartfs|mkfs|rm|resize|resizepart|rescue|set|toggle|disk_set|disk_toggle|name|cp|move)(?:[ \t]|` + shellCommandEnd + `)`,
				`(?i)` + shellCommandStart + `parted(?:[ \t]+` + diskReadOption + `)*[ \t]+` + diskWord + shellCommandEnd,
			},
		},
	},
}

func commandPatterns(commands []guardCommand) []string {
	var patterns []string
	for _, command := range commands {
		patterns = append(patterns, command.Patterns...)
	}
	return patterns
}

func configStrings(values []string) []any {
	list := make([]any, len(values))
	for i, value := range values {
		list[i] = value
	}
	return list
}

func selectedPackRule(id string, excluded []string) (guardeval.Rule, error) {
	rule, err := packRule(id)
	if err != nil || len(excluded) == 0 {
		return rule, err
	}
	commands := guardCommands(id)
	var kept []guardCommand
	for _, command := range commands {
		if !slices.Contains(excluded, command.ID) {
			kept = append(kept, command)
		}
	}
	if len(commands)-len(kept) != len(excluded) {
		return guardeval.Rule{}, errors.New("unknown or duplicate command exclusion")
	}
	if len(kept) == 0 {
		return guardeval.Rule{}, nil
	}
	ids := slices.Clone(excluded)
	slices.Sort(ids)
	config := rule.Evaluators[0].Config
	config["patterns"] = configStrings(commandPatterns(kept))
	config["pack_version"] = guardCommandCatalogVersion
	config["excluded_commands"] = configStrings(ids)
	return rule, nil
}

func managedPackRule(rule guardeval.Rule) (excluded []string, managed bool) {
	id, ok := packIDFromRule(rule.RuleID)
	if !ok || (rule.Enabled != nil && !*rule.Enabled) {
		return nil, false
	}
	rule.Enabled = nil
	if len(rule.Evaluators) == 1 {
		values, _ := rule.Evaluators[0].Config["excluded_commands"].([]any)
		for _, value := range values {
			command, ok := value.(string)
			if !ok {
				return nil, false
			}
			excluded = append(excluded, command)
		}
	}
	// Compare the entire rule, including metadata that Rule omits from JSON.
	expected, err := selectedPackRule(id, excluded)
	if err == nil && reflect.DeepEqual(rule, expected) {
		return excluded, true
	}
	return nil, isReleasedPackRule(rule)
}
