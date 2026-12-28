package layers

// pending lists the names each file still uses against the rules. It only
// shrinks: a change that clears one removes its entry, and a read that stays
// in the CLI moves to allowedCalls with its reason.
var pending = map[string][]string{
	"internal/cmd/bootstrap_impl.go": {
		"config.FilesFor",
	},
	"internal/cmd/top_impl.go": {
		"activity.NewTracker",
	},
}
