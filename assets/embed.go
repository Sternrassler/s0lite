package assets

import "embed"

// FS stellt die eingebettete Standardkonfiguration, Preistabelle und alle Standard-Prompts bereit.
//
//go:embed config.json prices.json prompts/*.md tips.txt
var FS embed.FS
