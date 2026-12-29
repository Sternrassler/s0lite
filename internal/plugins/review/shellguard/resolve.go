package shellguard

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
)

func HasRelativeCd(intent *DeliveryIntent) bool {
	for _, dc := range intent.DirChanges {
		if dc.IsCd && !filepath.IsAbs(dc.Path) {
			return true
		}
	}
	for _, pa := range intent.PendingAliases {
		for _, dc := range pa.DirChanges {
			if dc.IsCd && !filepath.IsAbs(dc.Path) {
				return true
			}
		}
	}
	return false
}

func applyPhysicalDirChanges(baseCwd string, changes []DirChange, label string) (string, string) {
	cwd := baseCwd
	for _, dc := range changes {
		nextDir, dirErr := resolvePhysicalDirStep(cwd, dc.Path)
		if dirErr != nil {
			return "", fmt.Sprintf("%s: Zielverzeichnis %q existiert nicht oder ist kein Verzeichnis", label, dc.Path)
		}
		cwd = nextDir
	}
	return cwd, ""
}

func ResolvePendingDeliveryIntent(ctx context.Context, effectiveCwd string, intent *DeliveryIntent) (*DeliveryIntent, string, bool, string) {
	if len(intent.PendingAliases) > 0 {
		return resolvePendingAliasChain(ctx, effectiveCwd, intent.PendingAliases)
	}

	cwd, dirErr := applyPhysicalDirChanges(effectiveCwd, intent.DirChanges, intent.CommandLabel)
	if dirErr != "" {
		return nil, "", false, dirErr
	}
	if !intent.PendingGitAlias {
		return intent, cwd, true, ""
	}
	resolved, isDeliv, extraDirs, aliasErr := resolveConfiguredGitAlias(ctx, cwd, intent)
	if aliasErr != "" {
		return nil, "", false, aliasErr
	}
	if !isDeliv {
		return nil, "", false, ""
	}
	finalCwd, extraErr := applyPhysicalDirChanges(cwd, extraDirs, resolved.CommandLabel)
	if extraErr != "" {
		return nil, "", false, extraErr
	}
	return resolved, finalCwd, true, ""
}

func resolvePendingAliasChain(ctx context.Context, effectiveCwd string, aliases []pendingGitAliasRef) (*DeliveryIntent, string, bool, string) {
	var resolvedDelivery *DeliveryIntent
	var resolvedCwd string
	for _, pa := range aliases {
		if pa.DirErr != "" {
			return nil, "", false, pa.DirErr
		}
		aliasCwd, dirErr := applyPhysicalDirChanges(effectiveCwd, pa.DirChanges, "git "+pa.Subcommand)
		if dirErr != "" {
			return nil, "", false, dirErr
		}
		aliasIntent := &DeliveryIntent{
			CommandLabel:     "git " + pa.Subcommand,
			DirChanges:       pa.DirChanges,
			PendingGitAlias:  true,
			GitSubcommand:    pa.Subcommand,
			GitSubArgs:       pa.Args,
			GitAssigns:       pa.Assigns,
			GitForbiddenOpt:  pa.ForbiddenOpt,
			GitInlineAliases: pa.InlineAliases,
			GitAliasVisited:  pa.AliasVisited,
			GitAliasDepth:    pa.AliasDepth,
		}
		resolved, isDeliv, extraDirs, aliasErr := resolveConfiguredGitAlias(ctx, aliasCwd, aliasIntent)
		if aliasErr != "" {
			return nil, "", false, aliasErr
		}
		if pa.PreCmdErr != "" {
			return nil, "", false, pa.PreCmdErr
		}
		if !isDeliv {
			continue
		}
		if pa.ChainErr != "" {
			return nil, "", false, pa.ChainErr
		}
		if resolvedDelivery != nil {
			return nil, "", false, "mehrere verkettete Delivery-Kommandos sind im Modus enforce blockiert"
		}
		finalCwd, extraErr := applyPhysicalDirChanges(aliasCwd, extraDirs, resolved.CommandLabel)
		if extraErr != "" {
			return nil, "", false, extraErr
		}
		resolvedDelivery = resolved
		resolvedCwd = finalCwd
	}
	if resolvedDelivery == nil {
		return nil, "", false, ""
	}
	return resolvedDelivery, resolvedCwd, true, ""
}

func ResolveTargetRef(ctx context.Context, repoRoot string, intent *DeliveryIntent) (string, string) {
	targetRef := strings.TrimSpace(intent.TargetRef)
	if intent.IsGitPush {
		effectiveRemote, pushCfgErr := checkGitPushRepoConfig(ctx, repoRoot, intent)
		if pushCfgErr != "" {
			return "", fmt.Sprintf("%s: %s", intent.CommandLabel, pushCfgErr)
		}
		if intent.ImplicitPushRefspec {
			resolvedRef, refCfgErr := resolveImplicitGitPushTargetRef(ctx, repoRoot, effectiveRemote)
			if refCfgErr != "" {
				return "", fmt.Sprintf("%s: %s", intent.CommandLabel, refCfgErr)
			}
			targetRef = resolvedRef
		}
	}
	if intent.IsGhDelivery && intent.GhReleaseTag != "" {
		resolvedGhRef, ghRefErr := resolveGhReleaseTargetRef(ctx, repoRoot, intent.GhReleaseTag, targetRef)
		if ghRefErr != "" {
			return "", fmt.Sprintf("%s: %s", intent.CommandLabel, ghRefErr)
		}
		targetRef = resolvedGhRef
	}
	if targetRef == "" {
		targetRef = "HEAD"
	}
	cleanRef, refErr := validateDeliveryTargetRef(targetRef)
	if refErr != nil {
		return "", fmt.Sprintf("%s: Ziel-Ref nicht eindeutig: %v", intent.CommandLabel, refErr)
	}
	return cleanRef, ""
}
