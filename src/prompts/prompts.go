package prompts

import _ "embed"

//go:embed repo-map.md
var RepoMap string

//go:embed compaction-prompt.md
var CompactionPrompt string

//go:embed plan-mode.md
var PlanMode string
