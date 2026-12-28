package shellguard

// Delivery-Guard-Grenzen: Der Guard prüft terminal-Aufrufe im Modus enforce strikt
// fail-closed (inkl. gängiger Kommando-Wrapper, Git-Aliase, effektiver Push-Konfiguration
// und Blockade zustandsverändernder Shell-/Alias-/Config-Mutationen). Beliebige opake
// Skriptdateien oder Binaries (z. B. ./deploy.sh), die intern Delivery-Befehle ausführen,
// sind konstruktionsbedingt nicht vollständig statisch analysierbar.
//
// Umgebungs- und Konfigurationsgrenze: CheckInheritedProcessEnv und gitConfigQueryEnv
// lesen ausschließlich die Prozessumgebung von s0lite, nicht den Laufzeit-Zustand einer
// bereits gestarteten PTY-Terminal-Shell. Mutationen an HOME, XDG_CONFIG_HOME, PATH oder
// GIT_*, die vor dem Wechsel in den Modus enforce (etwa unter assist/off oder bei
// deaktiviertem Plugin) oder über nicht statisch erfasste Shell-Pfade erfolgten, bleiben
// daher außerhalb dieser Prüfung; beim Wechsel auf enforce empfiehlt sich ein Shell-Reset
// (/terminals kill all bzw. reset=true).

type DirChange struct {
	Path     string
	IsCd     bool
	Physical bool
}

type pendingGitAliasRef struct {
	StmtIdx       int
	Subcommand    string
	Args          []shellWord
	Assigns       []envAssign
	ForbiddenOpt  string
	InlineAliases map[string]string
	AliasVisited  map[string]bool
	AliasDepth    int
	DirChanges    []DirChange
	DirErr        string
	PreCmdErr     string
	ChainErr      string
}

type DeliveryIntent struct {
	CommandLabel        string
	DirChanges          []DirChange
	TargetRef           string
	IsGitPush           bool
	IsGhDelivery        bool
	ImplicitPushRefspec bool
	PushRemote          string
	GhReleaseTag        string
	PushSafeRecurse     bool
	PushNoFollowTags    bool
	PushNoVerify        bool
	PendingGitAlias     bool
	GitSubcommand       string
	GitSubArgs          []shellWord
	GitAssigns          []envAssign
	GitForbiddenOpt     string
	GitInlineAliases    map[string]string
	GitAliasVisited     map[string]bool
	GitAliasDepth       int
	PendingAliases      []pendingGitAliasRef
}

type shellArithExpr struct {
	expr  string
	label string
}

type shellWord struct {
	value               string
	anyQuoted           bool
	hasVar              bool
	hasCmdSub           bool
	hasANSI             bool
	hasWildcard         bool
	isEnvAssign         bool
	envName             string
	envSubscript        string
	envHasSubscript     bool
	envSubscriptDynamic bool
	envRHS              string
	envValDynamic       bool
	cmdSubs             []string
	arithExprs          []shellArithExpr
	blockReasons        []string
}

func (w shellWord) isDynamic() bool {
	return w.hasVar || w.hasCmdSub || w.hasANSI
}

type shellStmt struct {
	words []shellWord
	// aus Redirections / unquoted Heredocs
	cmdSubs      []string
	arithExprs   []shellArithExpr
	blockReasons []string
	condExprs    [][]shellWord
	// rohe Heredoc-Bodys und Here-Strings (<<<) dieser Anweisung
	heredocBodies     []string
	hereStrings       []shellWord
	hasInputRedir     bool
	hasFileInputRedir bool
	// "", ";", "\n", "&&", "||", "|", "|&", "&"
	sepAfter     string
	pipeFromPrev bool
	hasSubshell  bool
	hasCompound  bool
}

type envAssign struct {
	name             string
	dynamic          bool
	hasANSI          bool
	subscript        string
	hasSubscript     bool
	subscriptDynamic bool
	rhs              string
}

func envAssignFromWord(w shellWord) envAssign {
	return envAssign{
		name:             w.envName,
		dynamic:          w.envValDynamic || w.isDynamic(),
		hasANSI:          w.hasANSI,
		subscript:        w.envSubscript,
		hasSubscript:     w.envHasSubscript,
		subscriptDynamic: w.envSubscriptDynamic,
		rhs:              w.envRHS,
	}
}
