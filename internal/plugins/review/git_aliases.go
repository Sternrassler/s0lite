package review

import "github.com/Sternrassler/s0lite/internal/plugins/review/gitscope"

const (
	// SnapshotModeCommit kennzeichnet ein Commit-Review (BASE..HEAD).
	SnapshotModeCommit = gitscope.SnapshotModeCommit
	// SnapshotModeWorkingTree kennzeichnet einen eingefrorenen Arbeitsbaum-Snapshot.
	SnapshotModeWorkingTree = gitscope.SnapshotModeWorkingTree
)

type (
	ManifestEntry       = gitscope.ManifestEntry
	Bundle              = gitscope.Bundle
	CommitCoverage      = gitscope.CommitCoverage
	SnapshotFile        = gitscope.SnapshotFile
	WorkingTreeSnapshot = gitscope.WorkingTreeSnapshot
	SnapshotOptions     = gitscope.SnapshotOptions
)
