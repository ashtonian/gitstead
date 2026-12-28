package layers

// pending lists the names each file still uses against the rules. It only
// shrinks: a change that clears one removes its entry, and a read that stays
// in the CLI moves to allowedCalls with its reason.
var pending = map[string][]string{
	"internal/cmd/bootstrap_impl.go": {
		"config.FilesFor",
	},
	"internal/cmd/helpers.go": {
		".Update",
	},
	"internal/cmd/jump_impl.go": {
		"os/exec",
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
}
