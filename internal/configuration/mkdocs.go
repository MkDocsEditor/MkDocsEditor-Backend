package configuration

type MkDocsConfiguration struct {
	ProjectPath string   `yaml:"projectPath"`
	ConfigFile  string   `yaml:"configFile"`
	DocsPath    string   `yaml:"docsPath"`
	Blacklist   []string `yaml:"blacklist"`
	// StateDir holds the Automerge state of the documents and the actor bindings.
	// It must not be inside DocsPath. Default: <projectPath>/.mkdocseditor
	StateDir string `yaml:"stateDir"`
	// History limits the size of the Automerge histories, see docs/sync-protocol.md
	// "History size and compaction"
	History HistoryConfiguration `yaml:"history"`
}

// HistoryConfiguration is when the server warns about and compacts large Automerge histories
type HistoryConfiguration struct {
	// WarnOperations logs pages with at least this many operations (default 500 000)
	WarnOperations int64 `yaml:"warnOperations"`
	// CompactOperations compacts pages with at least this many operations; 0 never compacts
	// (the default until the clients support archived epochs)
	CompactOperations int64 `yaml:"compactOperations"`
	// CompactIntervalDays is the least time between two compactions of a page (default 30)
	CompactIntervalDays int `yaml:"compactIntervalDays"`
	// ArchiveDays is how long an archived epoch is kept (default 183)
	ArchiveDays int `yaml:"archiveDays"`
}
