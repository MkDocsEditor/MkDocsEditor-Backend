package global

var (
	Version, Commit, Date = "dev", "dev", ""

	CfgFile string
	NoColor bool
	NoStyle bool

	// RebuildItemIDs rebuilds the item registry from the state directory, see
	// docs/stable-ids.md section 6
	RebuildItemIDs bool
)
