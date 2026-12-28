package layers

// pending lists the names each file still uses against the rules. It only
// shrinks: a change that clears one removes its entry, and a read that stays
// in the CLI moves to allowedCalls with its reason.
var pending = map[string][]string{
	"internal/cmd/bootstrap_impl.go": {
		"config.FilesFor",
	},
	"internal/cmd/doctor_impl.go": {
		".ReleaseLock",
		".RunLock",
		"gitops.ArchiveSize",
		"gitops.Git",
		"gitops.HasGitDir",
		"gitops.ParseRemoteURL",
		"gitops.ParseVersion",
		"os.CreateTemp",
		"os.Getenv",
		"os.Remove",
		"os/exec",
	},
	"internal/cmd/fleet_impl.go": {
		".Update",
		"launch.Build",
		"launch.New",
		"launch.ProcessEnv",
		"launch.RemotePlan",
		"os/exec",
	},
	"internal/cmd/helpers.go": {
		".Update",
		"pathutil.NewGuard",
	},
	"internal/cmd/jump_impl.go": {
		"os/exec",
	},
	"internal/cmd/muxy_projects.go": {
		".Reload",
		".Update",
		".WaitRunLock",
		"launch.ProcessEnv",
		"launch.ProjectsInStep",
	},
	"internal/cmd/root.go": {
		"config.DefaultConfigPath",
		"config.DefaultStatePath",
	},
	"internal/cmd/setup_impl.go": {
		".Save",
		"config.CheckNameGlob",
		"config.Defaults",
		"config.FilesFor",
		"config.Load",
		"config.NameMatches",
		"config.OpenDocument",
		"config.WithOptionalFile",
		"discovery.ListOwners",
		"discovery.RunDiscovery",
		"os.MkdirTemp",
		"os.RemoveAll",
		"os.WriteFile",
		"os/exec",
	},
	"internal/cmd/status_live_impl.go": {
		"gitops.GetStatus",
		"gitops.HasGitDir",
		"gitops.ScanConcurrency",
	},
	"internal/cmd/sync_impl.go": {
		".Reload",
		".RunLock",
		".Update",
		"notify.Send",
		"workspace.HookName",
	},
	"internal/cmd/top_impl.go": {
		"activity.NewTracker",
	},
	"internal/cmd/workspace_claim_impl.go": {
		".Reload",
		".Update",
		"agent.Holders",
		"agent.LeasePath",
		"agent.Unclaim",
		"pathutil.Below",
		"workspace.OfAgent",
		"workspace.Pick",
		"workspace.Retire",
		"workspace.Vacant",
	},
	"internal/cmd/workspace_full_impl.go": {
		".Reload",
		"workspace.TakeHeld",
	},
	"internal/cmd/workspace_impl.go": {
		".Update",
		"gitops.HasGitDir",
		"pathutil.RemoveEmptyParents",
		"workspace.DropCopies",
		"workspace.ForgetRuns",
		"workspace.OfAgent",
		"workspace.RemoveCache",
		"workspace.Retire",
	},
	"internal/cmd/workspace_open_impl.go": {
		"launch.New",
		"launch.ProcessEnv",
	},
	"internal/cmd/workspace_prune_impl.go": {
		"workspace.Retire",
	},
	"internal/cmd/workspace_reclaim_impl.go": {
		".Reload",
		".Update",
		"notify.Send",
		"workspace.Occupied",
		"workspace.Reclaimable",
		"workspace.Retire",
		"workspace.TakeHeld",
	},
	"internal/cmd/workspace_retire_impl.go": {
		".Update",
		"agent.LeasePath",
		"agent.StopAll",
		"workspace.CheckIdle",
		"workspace.ForgetRuns",
		"workspace.OfAgent",
		"workspace.Retire",
	},
	"internal/cmd/workspace_shrink.go": {
		"workspace.AgentState",
	},
}
