package cmd

import (
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/MkDocsEditor/MkDocsEditor-Backend/cmd/global"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/api"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/auth"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/collab"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/configuration"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/gitremote"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/gitstore"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/itemids"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/metrics"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/nativemem"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/push"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/reservations"
	"github.com/MkDocsEditor/MkDocsEditor-Backend/internal/wiki"
	"github.com/fatih/color"
	"github.com/pterm/pterm"
	"github.com/spf13/cobra"
)

const banner = `       _     _                         _   
 _____| |_ _| |___ ___ ___ ___ ___ ___| |_ 
|     | '_| . | . |  _|_ -|  _| -_|_ -|  _|
|_|_|_|_,_|___|___|___|___|_| |___|___|_|  

     REST Server for MkDocs projects.
===========================================

Listening at: %s:%d
Document path: %s

`

// shutdownTimeout limits the time requests get to finish on shutdown
const shutdownTimeout = 10 * time.Second

// rootCmd represents the base command when called without any subcommands
var rootCmd = &cobra.Command{
	Use:   "mkdocsrest",
	Short: "REST Server for MkDocs projects.",
	Long:  `mkdocsrest is the backend companion for the MkDocsEditor project.`,
	// this is the default command to run when no subcommand is specified
	RunE: runServer,
	// Execute prints the error
	SilenceErrors: true,
}

// runServer serves until SIGINT or SIGTERM
func runServer(cmd *cobra.Command, _ []string) error {
	// errors from here on are no usage errors
	cmd.SilenceUsage = true

	if err := configuration.InitConfig(global.CfgFile); err != nil {
		return err
	}
	setupUI()
	printStartupInfo()

	conf := configuration.CurrentConfig
	// before the first document is loaded
	defer nativemem.Start()()
	if err := collab.CheckStateDir(conf.MkDocs.StateDir, conf.MkDocs.DocsPath); err != nil {
		return fmt.Errorf("invalid state directory: %w", err)
	}
	registry, err := openItemRegistry(conf)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := registry.Close(); cerr != nil {
			log.Printf("Unable to close the item registry: %v", cerr)
		}
	}()
	treeManager := wiki.NewTreeManager(conf.MkDocs, registry)
	if registry.NeedsSeed() {
		var hints []itemids.ReservationHint
		if global.RebuildItemIDs {
			// the files and folders created by reservations keep the reservation ids
			if hints, err = reservations.ItemIDHints(conf.MkDocs.StateDir); err != nil {
				return fmt.Errorf("unable to read the reservations for the rebuild: %w", err)
			}
		}
		if err = collab.SeedItemRegistry(registry, treeManager, conf.MkDocs.StateDir, hints, global.RebuildItemIDs); err != nil {
			return err
		}
	}
	if _, err := api.ParseTrustedProxies(conf.Server.TrustedProxies); err != nil {
		return fmt.Errorf("invalid server.trustedProxies: %w", err)
	}
	authenticator, err := openAuthenticator(conf)
	if err != nil {
		return err
	}
	defer func() { _ = authenticator.Close() }()

	// the first tree, before anything reads it
	treeManager.CreateItemTree()
	syncServer, err := collab.NewSyncServer(treeManager, authenticator, conf.MkDocs.StateDir, conf.Server.CORS.AllowedOrigins)
	if err != nil {
		return fmt.Errorf("unable to open the state directory: %w", err)
	}
	defer syncServer.Close()
	if err = collab.ExcludeFromGit(conf.MkDocs.ProjectPath, conf.MkDocs.StateDir); err != nil {
		log.Printf("Unable to add the state directory to .git/info/exclude: %v", err)
	}

	fileWatcher, err := wiki.NewFileWatcher(conf.MkDocs.DocsPath, treeManager.CreateItemTree)
	if err != nil {
		return fmt.Errorf("unable to watch the docs folder: %w", err)
	}
	defer fileWatcher.Close()

	restService, err := api.NewRestService(conf.Server, treeManager, syncServer, authenticator)
	if err != nil {
		return err
	}

	metricsServer, err := startMetricsServer(conf)
	if err != nil {
		return fmt.Errorf("unable to start the metrics server: %w", err)
	}
	if metricsServer != nil {
		defer metricsServer.Shutdown(context.Background())
	}
	if conf.Server.Metrics.EventLog {
		syncServer.SetEventLog(os.Stdout)
	}

	gitCommitter, gitRemote, err := startGitCommitter(conf, authenticator, syncServer)
	if err != nil {
		return err
	}
	if gitCommitter != nil {
		restService.SetGitCommitter(gitCommitter)
	}
	if gitRemote != nil {
		restService.SetGitRemote(gitRemote)
	}
	history := conf.MkDocs.History
	syncServer.StartHistory(collab.HistoryLimits{
		WarnOperations:    history.WarnOperations,
		CompactOperations: history.CompactOperations,
		CompactInterval:   time.Duration(history.CompactIntervalDays) * 24 * time.Hour,
		ArchiveRetention:  time.Duration(history.ArchiveDays) * 24 * time.Hour,
	})
	if metricsServer != nil {
		metrics.Registry.MustRegister(api.NewMetricsCollector(syncServer, treeManager, gitCommitter))
	}
	notifier, err := startPush(conf, authenticator, syncServer)
	if err != nil {
		return err
	}
	if notifier != nil {
		restService.SetPush(notifier)
	}

	// shut down cleanly on SIGINT/SIGTERM: stop accepting requests, then flush all documents
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if gitRemote != nil {
		go gitRemote.Run(ctx)
	}
	go func() {
		<-ctx.Done()
		log.Printf("Shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		restService.Shutdown(shutdownCtx)
	}()

	serveErr := restService.Start()
	if notifier != nil {
		notifier.Close()
	}
	syncServer.Close()
	log.Printf("All documents saved")
	if gitCommitter != nil {
		gitCommitter.Close()
		log.Printf("All changes committed")
	}
	return serveErr
}

// openAuthenticator opens the account database and tells the admin what to do if it is empty
func openAuthenticator(conf configuration.Configuration) (*auth.Service, error) {
	authenticator, err := auth.Open(auth.Options{StateDir: conf.MkDocs.StateDir, Server: conf.Server})
	if err != nil {
		return nil, fmt.Errorf("unable to open the account database: %w", err)
	}
	switch {
	case !authenticator.Enabled():
		_, _ = color.New(color.FgYellow).Println("WARNING: server.auth.disabled is set: there is no authentication, everyone has full access to all files in the document path!")
	case authenticator.SetupRequired():
		log.Printf("No account exists yet. Create the first admin with this one-time setup link (valid 24 hours, `mkdocsrest setup-link` prints a new one):")
		if err = authenticator.PrintSetupLink(); err != nil {
			_ = authenticator.Close()
			return nil, fmt.Errorf("unable to create a setup link: %w", err)
		}
	}
	return authenticator, nil
}

// startMetricsServer serves the metrics if they are enabled. It returns nil if not.
func startMetricsServer(conf configuration.Configuration) (*metrics.Server, error) {
	if !conf.Server.Metrics.Enabled {
		return nil, nil
	}
	server, err := metrics.Listen(net.JoinHostPort(conf.Server.Metrics.Host, strconv.Itoa(conf.Server.Metrics.Port)))
	if err != nil {
		return nil, err
	}
	metrics.SetBuildInfo(global.Version, global.Commit)
	go server.Serve()
	log.Printf("Serving metrics at http://%s/metrics", server.Addr())
	return server, nil
}

// startPush starts sending Web Push messages if push is configured. It returns nil if not.
func startPush(conf configuration.Configuration, authenticator *auth.Service, syncServer *collab.SyncServer) (*push.Notifier, error) {
	cfg := conf.Server.Push
	if cfg.Disabled || len(cfg.AllowedHosts) == 0 {
		return nil, nil
	}
	subject := cfg.Subject
	for _, u := range []string{conf.Server.BackendURL, conf.Server.Auth.ClientURL, "mailto:mkdocseditor@localhost"} {
		if subject == "" {
			subject = u
		}
	}
	sender, err := push.NewSender(push.Options{StateDir: conf.MkDocs.StateDir, AllowedHosts: cfg.AllowedHosts, Subject: subject})
	if err != nil {
		return nil, fmt.Errorf("unable to start push: %w", err)
	}
	log.Printf("Web Push enabled for %s", strings.Join(cfg.AllowedHosts, ", "))
	return push.NewNotifier(sender, syncServer.Activity(), authenticator), nil
}

// startGitCommitter starts committing changes if git is enabled. It returns nil if not. The
// manager of the OAuth2 connection to the git host is nil unless git.oauth is set.
func startGitCommitter(conf configuration.Configuration, authenticator *auth.Service, syncServer *collab.SyncServer) (*gitstore.Committer, *gitremote.Manager, error) {
	if !conf.Git.Enabled {
		return nil, nil, nil
	}
	repo, err := gitstore.Open(conf.MkDocs.DocsPath, gitstore.Signature{Name: conf.Git.CommitterName, Email: conf.Git.CommitterEmail})
	if err != nil {
		return nil, nil, fmt.Errorf("git is enabled, but: %w", err)
	}
	gitRemote, err := startGitRemote(conf.Git, repo, authenticator)
	if err != nil {
		return nil, nil, err
	}
	opts := gitstore.CommitterOptions{
		AfterLeave:  time.Duration(conf.Git.CommitAfterLeave) * time.Minute,
		AfterIdle:   time.Duration(conf.Git.CommitAfterIdle) * time.Minute,
		MaxInterval: time.Duration(conf.Git.CommitMaxInterval) * time.Minute,
		Push:        conf.Git.Push,
		Remote:      conf.Git.Remote,
		Branch:      conf.Git.Branch,
	}
	if gitRemote != nil {
		opts.Credential = func(ctx context.Context) (*gitstore.Credential, error) {
			username, password, err := gitRemote.Credential(ctx)
			if err != nil {
				return nil, err
			}
			return &gitstore.Credential{URL: conf.Git.OAuth.URL, Username: username, Password: password}, nil
		}
	}
	gitCommitter, err := gitstore.NewCommitter(repo, authenticator, conf.MkDocs.StateDir, opts)
	if err != nil {
		return nil, nil, fmt.Errorf("unable to start the git committer: %w", err)
	}
	syncServer.SetChangeRecorder(gitCommitter)
	gitCommitter.Start(syncServer)
	log.Printf("git commits enabled")
	return gitCommitter, gitRemote, nil
}

// startGitRemote creates the manager of the OAuth2 connection to the git host, nil without git.oauth
func startGitRemote(conf configuration.GitConfiguration, repo *gitstore.Repo, authenticator *auth.Service) (*gitremote.Manager, error) {
	if !conf.OAuth.Enabled() {
		return nil, nil
	}
	secret, err := conf.OAuth.ClientSecret()
	if err != nil {
		return nil, err
	}
	repoName := conf.OAuth.Repo
	if repoName == "" {
		pushURL, err := repo.PushURL(conf.Remote)
		if err != nil {
			log.Printf("No push remote, git.oauth cannot be connected: %v", err)
		} else if repoName = gitremote.RepoOf(conf.OAuth.URL, pushURL); repoName == "" {
			log.Printf("The push remote %s is not an https URL on %s: git.oauth cannot be connected", gitremote.RedactURL(pushURL), conf.OAuth.URL)
		}
	}
	m, err := gitremote.New(conf.OAuth, secret, repoName, authenticator)
	if err != nil {
		return nil, err
	}
	state := "not connected"
	if g, _ := m.Stored(); g != nil {
		state = "connected as " + g.Login
	}
	log.Printf("Pushing with %s OAuth2 (%s), %s", m.Provider().Name(), conf.OAuth.URL, state)
	return m, nil
}

func setupUI() {
	if global.NoColor {
		pterm.DisableColor()
	}
	if global.NoStyle {
		pterm.DisableStyling()
	}
}

func printStartupInfo() {
	green := color.New(color.FgGreen).PrintfFunc()
	green(banner, configuration.CurrentConfig.Server.Host, configuration.CurrentConfig.Server.Port, configuration.CurrentConfig.MkDocs.DocsPath)
}

// openItemRegistry opens the item registry of the state directory, moving the old one aside
// first for --rebuild-item-ids. A registry that cannot be opened stops the start: a new one would
// change ids, see docs/stable-ids.md section 6.
func openItemRegistry(conf configuration.Configuration) (*itemids.Registry, error) {
	if global.RebuildItemIDs {
		log.Printf("Rebuilding the item registry (--rebuild-item-ids)")
		if err := itemids.PrepareRebuild(conf.MkDocs.StateDir); err != nil {
			return nil, fmt.Errorf("unable to move the item registry aside: %w", err)
		}
	}
	registry, err := itemids.Open(conf.MkDocs.StateDir)
	if err != nil {
		return nil, fmt.Errorf("unable to open the item registry: %w", err)
	}
	return registry, nil
}

// Execute adds all child commands to the root command and sets flags appropriately.
// This is called by main.main(). It only needs to happen once to the rootCmd.
func Execute() {
	rootCmd.Version = fmt.Sprintf("%s (commit %s, built %s)", global.Version, global.Commit, global.Date)
	rootCmd.PersistentFlags().StringVarP(&global.CfgFile, "config", "c", "", "path to the configuration file (default: ./mkdocsrest.yaml, ~/mkdocsrest.yaml, ~/.mkdocsrest/, /etc/mkdocsrest/)")
	rootCmd.PersistentFlags().BoolVar(&global.NoColor, "no-color", false, "disable colored output")
	rootCmd.PersistentFlags().BoolVar(&global.NoStyle, "no-style", false, "disable styled output")
	rootCmd.Flags().BoolVar(&global.RebuildItemIDs, "rebuild-item-ids", false, "rebuild the item registry items.db from the state directory (after it was lost); ids of items without a page state that moved since the upgrade change")

	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
