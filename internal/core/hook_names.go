package core

// Kanonische Hook-Namen für HookRegistry.Before/After/Wrap/Invoke/InvokeContext.
// Produktionscode darf Hook-Namen ausschließlich über diese Konstanten referenzieren.
const (
	HookAgentAcquireIdle = "agent.acquire_idle"
	HookAgentAttach      = "agent.attach"
	HookAgentCompact     = "agent.compact"
	HookAgentContent     = "agent.content"
	HookAgentCount       = "agent.count"
	HookAgentGoOn        = "agent.go_on"
	HookAgentKeep        = "agent.keep"
	HookAgentMore        = "agent.more"
	HookAgentNote        = "agent.note"
	HookAgentReady       = "agent.ready"
	HookAgentRestart     = "agent.restart"
	HookAgentSay         = "agent.say"
	HookAgentSections    = "agent.sections"
	HookAgentState       = "agent.state"
	HookAgentStream      = "agent.stream"
	HookAgentTurn        = "agent.turn"
	HookAgentWork        = "agent.work"

	HookChatChange = "chat.change"
	HookChatChoose = "chat.choose"
	HookChatEnd    = "chat.end"
	HookChatNew    = "chat.new"
	HookChatOld    = "chat.old"
	HookChatReset  = "chat.reset"
	HookChatResume = "chat.resume"
	HookChatStart  = "chat.start"

	HookCommandsCleanup  = "commands.cleanup"
	HookCommandsShutdown = "commands.shutdown"

	HookCompactEstimate = "compact.estimate"
	HookCompactReport   = "compact.report"
	HookCompactSummary  = "compact.summary"

	HookCompactionAfter  = "compaction.after"
	HookCompactionFinish = "compaction.finish"

	HookContextInfo = "context.info"

	HookCoreConfigLoad = "core.config.load"
	HookCoreUIClear    = "core.ui.clear"

	HookCwdReload = "cwd.reload"

	HookExtensionsInfo = "extensions.info.info"

	HookInputAbove  = "input.above"
	HookInputAsking = "input.asking"
	HookInputHints  = "input.hints"
	HookInputKey    = "input.key"
	HookInputLayout = "input.layout"
	HookInputNotes  = "input.notes"
	HookInputPaste  = "input.paste"
	HookInputRun    = "input.run"

	HookKernelAnswer     = "kernel.answer"
	HookKernelAnswered   = "kernel.answered"
	HookKernelAttempt    = "kernel.attempt"
	HookKernelBusy       = "kernel.busy"
	HookKernelCancelTurn = "kernel.cancel_turn"
	HookKernelConfigure  = "kernel.configure"
	HookKernelHandle     = "kernel.handle"
	HookKernelMessage    = "kernel.message"
	HookKernelRun        = "kernel.run"
	HookKernelSession    = "kernel.session"
	HookKernelStart      = "kernel.start"

	HookLLMAPI        = "llm.api"
	HookLLMAuth       = "llm.auth"
	HookLLMAuthReady  = "llm.auth_ready"
	HookLLMCalling    = "llm.calling"
	HookLLMComplete   = "llm.complete"
	HookLLMCurrent    = "llm.current"
	HookLLMFetch      = "llm.fetch"
	HookLLMModels     = "llm.models"
	HookLLMPace       = "llm.pace"
	HookLLMRateLimits = "llm.rate_limits"
	HookLLMWaiting    = "llm.waiting"

	HookModelChooseModel    = "model.choose_model"
	HookModelChooseProvider = "model.choose_provider"

	HookPluginsChanged  = "plugins.changed"
	HookPluginsDownload = "plugins.download"
	HookPluginsManifest = "plugins.manifest"

	HookProgressBegin = "progress.begin"
	HookProgressRows  = "progress.rows"
	HookProgressTint  = "progress.tint"

	HookReviewUsage = "review.usage"

	HookSessionReceive = "session.receive"

	HookStatsRecord = "stats.record"

	HookStatusline      = "statusline"
	HookStatuslineItems = "statusline.items"

	HookTerminalCwd     = "terminal.cwd"
	HookTerminalRunning = "terminal.running"
	HookTerminalSpawn   = "terminal.spawn"

	HookToolsExecute = "tools.execute"
	HookToolsFinish  = "tools.finish"
	HookToolsGroup   = "tools.group"
	HookToolsInvoke  = "tools.invoke"
	HookToolsList    = "tools.list"
	HookToolsRun     = "tools.run"
	HookToolsStart   = "tools.start"
	HookToolsTitle   = "tools.title"

	HookTrustChoose = "trust.choose"

	HookUIBottomLines = "ui.bottom_lines"
)
