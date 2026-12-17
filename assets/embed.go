package assets

import "embed"

// FS stellt die eingebettete Standardkonfiguration und alle Standard-Prompts bereit.
//
//go:embed config.json prompts/*.md tips.txt
var FS embed.FS
