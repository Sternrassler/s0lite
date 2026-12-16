package assets

import "embed"

// FS stellt die eingebettete Standardkonfiguration und alle Standard-Prompts bereit.
//
//go:embed config.json prompts/*.md
var FS embed.FS
