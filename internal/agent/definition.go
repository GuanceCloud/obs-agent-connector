package agent

type Backend string

const (
	BackendExternal Backend = "external"
	BackendBuiltin  Backend = "builtin"
)

type Definition struct {
	Name                     string
	Backend                  Backend
	BuiltinHookFile          string
	PluginName               string
	AgentCommand             string
	SupportedPlatforms       []string
	GitHubUnixInstaller      string
	GitHubReleaseBaseEnv     string
	WindowsInstaller         string
	ReleaseArchiveEnv        string
	PackageScript            string
	SupportsCaptureContent   bool
	PackageArgs              []string
	PackageRootArg           bool
	DiscoveryCommandOptional bool
	DiscoverCommand          func(goos string) (string, bool)
	Env                      []string
	InstallArgs              []string
	WindowsArgs              []string
	Markers                  []string
	ConfigFiles              []string
	EnabledJSONPath          []string
	RemoveCmds               [][]string
	RemoveFallbackCmd        []string
	RemovePaths              []string
	KeepConfigOnRemove       bool
	RemoveCleanupDetails     []string
	RemoveCleanup            func(Definition) error
	Hidden                   bool
	Resolve                  func(Definition) Definition
	ResolveInstall           func(Definition) (Definition, error)
	ResolveRemove            func(Definition) Definition
	ResolveDiscovery         func(Definition) (Definition, bool)
	ResolveInstalled         func(Definition) (string, bool)
	StatusDetails            func(Definition) [][2]string
}

func (d Definition) IsBuiltin() bool {
	return d.Backend == BackendBuiltin
}

type Candidate struct {
	Plugin            Definition
	DetectedCmd       string
	InstalledPath     string
	InstalledVersion  string
	Supported         bool
	UnsupportedReason string
}
