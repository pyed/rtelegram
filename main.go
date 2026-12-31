package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata" // time zones, for systems and containers without them

	telegram "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/pyed/rtapi"
)

var version = "dev"

const (
	defaultRtorrentAddress = "localhost:5000"
	defaultMaxResponseMiB  = 64
	defaultLiveInterval    = 3 * time.Second
	defaultLiveUpdates     = 5
	defaultAddTimeout      = 15 * time.Second
	maxTelegramMessage     = 4096
	maxTorrentFileSize     = 16 << 20
	// Replies longer than this many messages are attached as a text file.
	maxMessageChunks    = 3
	maxTelegramAttempts = 4
	// Longer rate-limit waits are not worth holding the bot for.
	maxRetryAfter = 2 * time.Minute
	// Unauthorized users are logged once each, up to this many.
	maxIgnoredUsers = 1000
)

// principals are the Telegram users the bot answers, by user ID.
type principals struct {
	ids map[int64]struct{}
}

// setupMaster is the placeholder master the setup steps start the bot with,
// to learn the user's real ID. No Telegram account has it.
const setupMaster = 1

// setup reports whether the only master is the setup placeholder.
func (p principals) setup() bool {
	_, ok := p.ids[setupMaster]
	return ok && len(p.ids) == 1
}

// dataRootOff is the -data-root value that turns /get, /scrub, and deldata off.
const dataRootOff = "off"

type config struct {
	token           string
	tokenFile       string
	masters         principals
	rtorrentAddress string
	maxResponseMiB  int64
	addStopped      bool
	logFile         string
	watchInterval   time.Duration
	stallAfter      time.Duration
	lowDisk         uint64
	indexerURL      string
	indexerKey      string
	feedInterval    time.Duration
	dataRoot        string
	downloadRoot    string
	linkURL         string // without a slash at its end; "" for no links
	linkListen      string
	paths           pathMap // -path-map
	location        *time.Location
	statePath       string
	noLive          bool
	showVersion     bool
	configPath      string // -config
	doctor          bool
	install         bool
	uninstall       bool
	// settings are the options given by flag, config file, or environment,
	// by flag name, which -install saves to the config file.
	settings map[string]string
	// rewriteConfig reports whether -install must write the config file:
	// settings came from somewhere other than an existing config file.
	rewriteConfig bool
}

type messageThreadIDKey struct{}

// silentKey marks the context of messages that are to make no sound.
type silentKey struct{}

func silently(ctx context.Context) bool {
	silent, _ := ctx.Value(silentKey{}).(bool)
	return silent
}

type httpDoer interface {
	Do(*http.Request) (*http.Response, error)
}

type application struct {
	bot           *telegram.Bot
	rtorrent      *rtapi.Rtorrent
	httpClient    httpDoer
	logger        *log.Logger
	token         string
	botUsername   string
	masters       principals
	watchInterval time.Duration
	stallAfter    time.Duration
	lowDisk       uint64            // warn below this many free bytes; 0 disables
	now           func() time.Time  // the clock; nil means time.Now
	network       http.RoundTripper // carries what releases are fetched with; nil is the real one
	indexer       *indexer          // nil without -indexer-url
	links         *links            // nil without -link-url
	feedInterval  time.Duration
	// dataRoot is read through dataRootPath, since it may be set while the
	// bot runs, and dataRootWhy says why it is that; dataRootMu guards them.
	dataRoot     string
	dataRootWhy  finding
	dataRootMu   sync.RWMutex
	downloadRoot string
	paths        pathMap // where rTorrent's folders are on this machine
	addStopped   bool
	noLive       bool
	interval     time.Duration
	duration     int
	// retryDelay is the first wait before trying a Telegram request again
	// after a failure a moment may cure; 0 is a second.
	retryDelay time.Duration
	// queues hold each chat's updates for its handler (dispatch); queuesMu
	// guards the map. typingDelay is how long a message's handling takes
	// before the chat shows the bot typing; 0 is a second.
	queuesMu    sync.Mutex
	queues      map[int64]chan *models.Update
	typingDelay time.Duration
	// addTimeout bounds how long an add waits for rTorrent to load the torrent.
	addTimeout      time.Duration
	addPollInterval time.Duration
	// trackerPatience is how long a tracker has to answer the torrent that tries
	// its new address; 0 is a minute.
	trackerPatience time.Duration

	// telegramErrors are the failures to receive messages logged lately,
	// watchErrors those of the indexer's searches for watch rules, ruleErrors
	// those of checking the rules, and digestErrorLog those of digests and the
	// traffic count.
	telegramErrors errorLog
	watchErrors    errorLog
	ruleErrors     errorLog
	digestErrorLog errorLog

	// outbox holds what the bot says on its own until it is sent.
	outbox outbox

	// For /doctor: when the bot started, what is unsafe about its settings,
	// and how its clock compares with Telegram's.
	startedAt     time.Time
	warnings      []string
	telegramClock *serverClock

	state     *state
	screens   screenStore
	ignoredMu sync.Mutex
	// trafficCounted and trafficSaved are when traffic was last counted, and
	// saved, trafficUnsaved whether it has grown since, and transfers each
	// torrent's totals at the last look; trafficMu guards them.
	trafficMu      longLock
	trafficCounted time.Time
	trafficSaved   time.Time
	trafficUnsaved bool
	transfers      map[string]rtapi.Transfer
	// uploadMu sends files one at a time, and bulkMu does bulk actions so,
	// rules' included.
	uploadMu longLock
	bulkMu   longLock
	// leftoversMu lets one /leftovers look at a time.
	leftoversMu longLock
	// typed answers what is typed after the bot's name.
	typed typedList
	// ruleMemories are what the checks keep of each rule, and rulesPID and
	// rulesTotals tell which run of rTorrent the last check saw; bulkMu guards
	// them.
	ruleMemories map[torrentRule]*ruleMemory
	rulesPID     int
	rulesTotals  [2]uint64
	// diskSpace says how much is free on the disk that holds a folder, and how
	// large it is; nil asks the system. spaceTrial and spacePoll take the place
	// of the constants when they are not 0.
	diskSpace  func(dir string) (free, total uint64, err error)
	spaceTrial uint64
	spacePoll  time.Duration
	// scrubMu lets one check read torrents' data at a time. It guards the share
	// that needs no more reading, when damage was last told of, the folders that
	// were told to be empty ("" is the data root), and the hash of a torrent
	// about which rTorrent did not answer. scrubNow is what is being read, and
	// scrubErrors are the failures lately.
	scrubMu     longLock
	shareRead   dayShare
	damageTold  time.Time
	scrubTold   map[string]bool
	scrubStuck  string
	scrubNow    readingNow
	scrubErrors errorLog
	// readAt reads a file of a torrent; nil reads it from the disk.
	readAt func(file *os.File, p []byte, off int64) (int, error)
	// rest waits between such reads; nil is waitFor.
	rest func(ctx context.Context, duration time.Duration) bool
	// statusMu keeps status messages from changing while they are updated.
	statusMu longLock
	// limitMu keeps changes of the speed limits from crossing; limitError is the
	// last error that checking them logged, which it does not repeat.
	limitMu    longLock
	limitError string
	ignored    map[int64]struct{}
	wg         sync.WaitGroup
}

func main() {
	if runAsService() {
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop) // so that a second Ctrl+C does not wait for anything
	if err := run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "rtelegram:", err)
		os.Exit(1)
	}
}

// A world is what the bot runs in, besides its settings. The zero value is the
// real one, and tests make their own.
type world struct {
	network http.RoundTripper // carries the requests to HTTP addresses
	listen  listening         // opens the port that links to files lead to
	// before sees the bot before it starts.
	before func(*application)
}

func run(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	return runIn(ctx, world{}, args, getenv, stdout, stderr)
}

func runIn(ctx context.Context, world world, args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	cfg, err := parseConfig(args, getenv, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}
	if cfg.showVersion {
		_, err := fmt.Fprintln(stdout, version)
		return err
	}
	if cfg.uninstall {
		return uninstallService(newServiceHost(stdout))
	}
	if cfg.install {
		return installService(ctx, cfg, newServiceHost(stdout))
	}

	appState, err := loadState(cfg.statePath)
	if err != nil {
		return err
	}

	logger := log.New(stdout, "", log.LstdFlags)
	if cfg.doctor {
		logger.SetOutput(io.Discard) // the log is the running bot's
	} else if cfg.logFile != "" {
		logFile, err := openLogFile(cfg.logFile, maxLogSize)
		if err != nil {
			return fmt.Errorf("open log file: %w", err)
		}
		defer logFile.Close()
		logger.SetOutput(logFile)
	}

	if cfg.location != nil {
		time.Local = cfg.location
	}

	telegramClock := new(serverClock)
	httpClient := boundedClient{client: &http.Client{Transport: world.network}, request: telegramTimeout, upload: uploadTimeout}
	forTelegram := httpClient
	forTelegram.clock = telegramClock
	var app *application
	b, err := telegram.New(cfg.token,
		telegram.WithSkipGetMe(),
		telegram.WithHTTPClient(60*time.Second, fileSender{forTelegram}),
		telegram.WithAllowedUpdates(telegram.AllowedUpdates{models.AllowedUpdateMessage, models.AllowedUpdateCallbackQuery, models.AllowedUpdateInlineQuery}),
		telegram.WithNotAsyncHandlers(),
		telegram.WithInitialOffset(appState.data.Taken.last(botID(cfg.token), time.Now())),
		telegram.WithErrorsHandler(func(err error) { app.telegramFailed(err) }),
		telegram.WithDefaultHandler(func(handlerCtx context.Context, _ *telegram.Bot, update *models.Update) {
			app.dispatch(handlerCtx, update)
		}),
	)
	if err != nil {
		return fmt.Errorf("telegram: %s", redact(cfg.token, err.Error()))
	}

	// rTorrent may not be answering yet, as after a reboot that starts the
	// bot first; the bot starts anyway, and can say when rTorrent is down.
	rtorrent, err := rtapi.NewClient(cfg.rtorrentAddress)
	if err != nil {
		return fmt.Errorf("rTorrent: %w", err)
	}
	rtorrent.MaxResponseSize = cfg.maxResponseMiB << 20
	rtorrent.HTTPClient = httpClient.client

	app = &application{
		bot:             b,
		rtorrent:        rtorrent,
		httpClient:      httpClient,
		network:         world.network,
		logger:          logger,
		token:           cfg.token,
		masters:         cfg.masters,
		watchInterval:   cfg.watchInterval,
		stallAfter:      cfg.stallAfter,
		lowDisk:         cfg.lowDisk,
		feedInterval:    cfg.feedInterval,
		downloadRoot:    cfg.downloadRoot,
		paths:           cfg.paths,
		addStopped:      cfg.addStopped,
		noLive:          cfg.noLive,
		interval:        defaultLiveInterval,
		duration:        defaultLiveUpdates,
		addTimeout:      defaultAddTimeout,
		addPollInterval: time.Second,
		warnings:        securityWarnings(cfg),
		telegramClock:   telegramClock,
		state:           appState,
	}
	if cfg.indexerURL != "" {
		app.indexer = newIndexer(cfg.indexerURL, cfg.indexerKey)
		app.indexer.network = world.network
	}
	if cfg.linkURL != "" && !cfg.doctor { // only a bot that runs answers them
		app.links = newLinks(cfg.linkURL, cfg.linkListen)
		app.links.open = world.listen
	}
	if world.before != nil {
		world.before(app)
	}
	if cfg.doctor {
		return app.runDoctor(ctx, cfg, stdout)
	}
	app.startedAt = time.Now()
	// The network may not be up yet either. Only a refused token ends the bot.
	username, telegramErr := app.identify(ctx)
	if telegramErr != nil && tokenRefused(telegramErr) {
		return fmt.Errorf("telegram authorization: %w", telegramErr)
	}
	startupCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	_, rtorrentErr := rtorrent.GetVersionContext(startupCtx)
	dataRoot, dataRootWhy, dataRootPending := chooseDataRoot(startupCtx, cfg, rtorrent)
	cancel()
	app.setDataRoot(dataRoot, dataRootWhy)

	logger.Printf("[INFO] rtelegram %s; rTorrent=%s", version, redactAddress(cfg.rtorrentAddress))
	if rtorrentErr != nil {
		logger.Printf("[WARN] rTorrent is not answering (%s); rtelegram runs anyway, and /notify can tell chats when rTorrent is down and back",
			redact(cfg.token, rtorrentErr.Error()))
	}
	logger.Printf("[INFO] %s", dataRootWhy.text)
	for _, warning := range app.warnings {
		logger.Printf("[WARN] %s", warning)
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	ctx, end := withLifetimes(ctx)
	defer end()
	if dataRootPending {
		app.launch(ctx, func(ctx context.Context) { app.resolveDataRoot(ctx, cfg, dataRootRetry) })
	}
	app.resumeOutbox()
	app.launch(ctx, app.watchOutbox)
	app.launch(ctx, app.watchEvents)
	app.launch(ctx, app.watchLimits)
	app.launch(ctx, app.watchDigest)
	app.launch(ctx, app.watchStatus)
	app.launch(ctx, app.watchRules)
	app.launch(ctx, app.watchFeeds)
	app.launch(ctx, app.watchScrub)
	app.launch(ctx, app.watchRepairs)
	if app.links != nil {
		app.launch(ctx, app.watchLinks)
	}
	if app.indexer != nil {
		logger.Printf("[INFO] Indexer: %s", indexerName(cfg.indexerURL))
	}
	if telegramErr != nil {
		logger.Printf("[WARN] Telegram is not answering (%s); rtelegram tries until it does", telegramErr)
		username, telegramErr = app.awaitTelegram(ctx)
	}
	if telegramErr == nil {
		app.botUsername = username
		logger.Printf("[INFO] Authorized as @%s", username)
		if cfg.masters.setup() {
			logger.Printf("[INFO] Setup: the only master is %d, a placeholder. Send @%s a private message from your Telegram account: "+
				"it replies with your user ID, which also appears in this log. Then restart with RT_MASTERS (or -masters) set to that ID.",
				setupMaster, username)
		}
		app.launch(ctx, app.registerCommands)
		b.Start(ctx)
	}
	if ctx.Err() != nil {
		logger.Printf("[INFO] Told to stop")
	}
	stop()
	// Save what was counted since the last save, such as traffic: at once, since
	// whoever stops the bot may not wait for what people asked for.
	save := func() {
		if err := appState.update(func(*stateData) {}); err != nil {
			logger.Printf("[ERROR] save state: %s", err)
		}
	}
	save()
	app.wg.Wait()
	save()
	if telegramErr != nil && tokenRefused(telegramErr) {
		return fmt.Errorf("telegram authorization: %w", telegramErr)
	}
	return nil
}

func parseConfig(args []string, getenv func(string) string, stderr io.Writer) (config, error) {
	var cfg config
	var mastersText string
	fs := flag.NewFlagSet("rtelegram", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage of rtelegram:\n")
		fs.PrintDefaults()
		fmt.Fprintf(stderr, "Every setting can also come from the environment: RT_ and its name in capitals, as RT_TOKEN for -token and RT_LOW_DISK for -low-disk.\n")
	}
	fs.StringVar(&cfg.token, "token", "", "Telegram bot token")
	fs.StringVar(&cfg.tokenFile, "token-file", "", "Read the Telegram bot token from this file, such as a Docker secret")
	fs.StringVar(&mastersText, "masters", "", "Comma-separated numeric Telegram user IDs")
	fs.StringVar(&cfg.rtorrentAddress, "url", "", "rTorrent address: an SCGI socket path or host:port, or an http(s):// XML-RPC URL (default "+defaultRtorrentAddress+")")
	fs.Int64Var(&cfg.maxResponseMiB, "max-response-mib", defaultMaxResponseMiB, "Largest rTorrent response to accept, in MiB; raise it for very large libraries")
	fs.BoolVar(&cfg.addStopped, "add-stopped", false, "Add torrents without starting them")
	fs.StringVar(&cfg.logFile, "logfile", "", "Send logs to a file, which is moved aside to FILE.1 at 10 MiB")
	fs.DurationVar(&cfg.watchInterval, "watch-interval", defaultWatchInterval, "How often to check rTorrent for notifications")
	fs.DurationVar(&cfg.stallAfter, "stall-after", defaultStallAfter, "Report a download as stalled after this long without progress (0 disables)")
	lowDisk := fs.String("low-disk", "5G", "Report low disk space below this much free space where rTorrent saves data (0 disables)")
	fs.StringVar(&cfg.indexerURL, "indexer-url", "", "Address of Prowlarr, or of a Torznab endpoint such as Jackett's, for find and watch")
	fs.StringVar(&cfg.indexerKey, "indexer-key", "", "API key of the indexer")
	fs.DurationVar(&cfg.feedInterval, "feed-interval", defaultFeedInterval, "How often watch rules look for new releases")
	fs.StringVar(&cfg.dataRoot, "data-root", "", "Local directory beneath which /get, /scrub, and deldata may read and delete data "+
		"(default: rTorrent's download directory, when rTorrent runs on this machine; off turns them off)")
	fs.StringVar(&cfg.downloadRoot, "download-root", "", "Absolute rTorrent directory that upload captions may choose download directories under (default: rTorrent's default directory)")
	fs.StringVar(&cfg.linkURL, "link-url", "", "Address at which your devices reach the bot for links to files, which it then serves, such as http://192.168.1.10:8750 (default: no links)")
	fs.StringVar(&cfg.linkListen, "link-listen", "", "Where to listen for them, such as 127.0.0.1:8750 behind a proxy (default: everywhere, on the port of -link-url)")
	pathRules := fs.String("path-map", "", "Where this machine has rTorrent's folders, when it sees them under other paths, as when rTorrent runs in a container: "+
		"/downloads=/volume1/downloads, with commas between several")
	timezone := fs.String("timezone", "", "Time zone of quiet hours, digests, and the log, such as Europe/Berlin (default: the system's)")
	fs.StringVar(&cfg.statePath, "state", "", "File where rtelegram keeps settings such as sort orders (default: rtelegram/state.json in the user's config directory)")
	fs.BoolVar(&cfg.noLive, "no-live", false, "Do not edit messages with live updates")
	fs.BoolVar(&cfg.showVersion, "version", false, "Print the rtelegram version and exit")
	fs.StringVar(&cfg.configPath, "config", "", "Read settings from this file: a flag name and value per line, such as token = 123:abc")
	fs.BoolVar(&cfg.doctor, "doctor", false, "Check that rtelegram can work with these settings, say what is wrong and what to do, and exit")
	fs.BoolVar(&cfg.install, "install", false, "Save these settings to the config file and start rtelegram with the system")
	fs.BoolVar(&cfg.uninstall, "uninstall", false, "Stop starting rtelegram with the system")
	if err := fs.Parse(args); err != nil {
		return config{}, err
	}
	if len(fs.Args()) != 0 {
		return config{}, unexpectedArguments(fs.Args())
	}
	if cfg.showVersion {
		return cfg, nil
	}
	if cfg.install && cfg.uninstall {
		return config{}, errors.New("-install and -uninstall cannot be used together")
	}
	if cfg.uninstall {
		return cfg, nil
	}
	cfg.rewriteConfig = cfg.configPath == ""
	fs.Visit(func(f *flag.Flag) { cfg.rewriteConfig = cfg.rewriteConfig || !nonSettings[f.Name] })
	if cfg.configPath != "" {
		if err := applyConfigFile(fs, cfg.configPath); err != nil {
			return config{}, err
		}
	}
	fromEnvironment, err := applyEnvironment(fs, getenv)
	if err != nil {
		return config{}, err
	}
	cfg.rewriteConfig = cfg.rewriteConfig || fromEnvironment
	fromTokenFile := cfg.tokenFile != "" && strings.TrimSpace(cfg.token) == ""
	if fromTokenFile {
		// A service may run elsewhere, so the path saved for it is absolute.
		if cfg.tokenFile, err = filepath.Abs(cfg.tokenFile); err != nil {
			return config{}, fmt.Errorf("-token-file: %w", err)
		}
		fs.Set("token-file", cfg.tokenFile)
		token, err := os.ReadFile(cfg.tokenFile)
		if err != nil {
			return config{}, fmt.Errorf("-token-file: %w", err)
		}
		cfg.token = strings.TrimSpace(string(token))
	}
	cfg.settings = make(map[string]string)
	fs.Visit(func(f *flag.Flag) {
		if !nonSettings[f.Name] {
			cfg.settings[f.Name] = f.Value.String()
		}
	})
	if fromTokenFile {
		delete(cfg.settings, "token") // it stays in its file
	} else {
		delete(cfg.settings, "token-file")
	}
	if strings.TrimSpace(cfg.token) == "" {
		return config{}, errors.New("telegram token is missing")
	}
	masters, err := parsePrincipals(mastersText)
	if err != nil {
		return config{}, err
	}
	cfg.masters = masters
	if strings.TrimSpace(cfg.rtorrentAddress) == "" {
		cfg.rtorrentAddress = defaultRtorrentAddress
	}
	if cfg.statePath == "" {
		if cfg.statePath, err = defaultStatePath(); err != nil {
			return config{}, err
		}
	}
	if cfg.maxResponseMiB < 1 || cfg.maxResponseMiB > 1<<16 {
		return config{}, errors.New("-max-response-mib must be between 1 and 65536")
	}
	if cfg.watchInterval < 5*time.Second {
		return config{}, errors.New("-watch-interval must be at least 5s")
	}
	if cfg.stallAfter < 0 {
		return config{}, errors.New("-stall-after must not be negative")
	}
	if cfg.lowDisk, err = parseSize(*lowDisk); err != nil {
		return config{}, fmt.Errorf("-low-disk: %w", err)
	}
	if cfg.paths, err = parsePathMap(*pathRules); err != nil {
		return config{}, fmt.Errorf("-path-map: %w", err)
	}
	if *timezone != "" {
		if cfg.location, err = time.LoadLocation(*timezone); err != nil {
			return config{}, fmt.Errorf("-timezone: %w; use a name such as Europe/Berlin", err)
		}
	}
	if cfg.indexerURL != "" {
		if parsed, err := url.Parse(cfg.indexerURL); err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return config{}, errors.New("-indexer-url must be an http:// or https:// URL")
		}
	}
	if cfg.linkURL, cfg.linkListen, err = parseLinkAddress(cfg.linkURL, cfg.linkListen); err != nil {
		return config{}, err
	}
	if cfg.feedInterval < 5*time.Minute {
		return config{}, errors.New("-feed-interval must be at least 5m")
	}
	if cfg.dataRoot != "" && cfg.dataRoot != dataRootOff {
		if !filepath.IsAbs(cfg.dataRoot) {
			return config{}, errors.New("-data-root must be an absolute path, or off")
		}
		cfg.dataRoot = filepath.Clean(cfg.dataRoot)
	}
	if cfg.downloadRoot != "" {
		// rTorrent interprets download directories on its own host, so this is
		// a slash-separated path whatever the local OS.
		if !path.IsAbs(cfg.downloadRoot) {
			return config{}, errors.New("-download-root must be an absolute path")
		}
		cfg.downloadRoot = path.Clean(cfg.downloadRoot)
	}
	return cfg, nil
}

// parsePrincipals reads the comma-separated user IDs of the masters.
// Usernames are refused: they can be changed and then taken by someone else.
func parsePrincipals(text string) (principals, error) {
	p := principals{ids: make(map[int64]struct{})}
	if strings.TrimSpace(text) == "" {
		return p, errors.New("at least one Telegram master is required")
	}
	for _, raw := range strings.Split(text, ",") {
		value := strings.TrimSpace(raw)
		if value == "" {
			return principals{}, errors.New("telegram masters must not contain empty entries")
		}
		id, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return principals{}, fmt.Errorf("telegram masters must be numeric user IDs, and %q is not; usernames are refused because they can change hands. "+
				"To find your ID, start rtelegram with RT_MASTERS=1 and message the bot: its log shows the ID of each user it ignores", value)
		}
		if id <= 0 {
			return principals{}, fmt.Errorf("invalid Telegram user ID %q", value)
		}
		p.ids[id] = struct{}{}
	}
	return p, nil
}

func (p principals) authorized(user *models.User) bool {
	if user == nil {
		return false
	}
	_, ok := p.ids[user.ID]
	return ok
}

func parseCommand(message *models.Message, botUsername string) (string, []string, bool) {
	if message == nil {
		return "", nil, false
	}
	fields := strings.Fields(message.Text)
	if len(fields) == 0 {
		return "", nil, false
	}
	first := fields[0]
	slashed := strings.HasPrefix(first, "/")
	if message.Chat.Type != models.ChatTypePrivate && !slashed {
		return "", nil, false
	}
	first = strings.TrimPrefix(first, "/")
	command, suffix, hasSuffix := strings.Cut(first, "@")
	if hasSuffix && (suffix == "" || !strings.EqualFold(suffix, botUsername)) {
		return "", nil, false
	}
	if command == "" {
		return "", nil, false
	}
	return strings.ToLower(command), fields[1:], true
}

func documentOptions(message *models.Message, botUsername string) (string, bool) {
	if message == nil || message.Document == nil {
		return "", false
	}
	if message.Chat.Type == models.ChatTypePrivate {
		return message.Caption, true
	}
	caption := *message
	caption.Text = message.Caption
	command, arguments, ok := parseCommand(&caption, botUsername)
	if !ok || (command != "add" && command != "ad") {
		return "", false
	}
	return strings.Join(arguments, " "), true
}

func (a *application) handle(ctx context.Context, update *models.Update) {
	if update != nil && update.CallbackQuery != nil {
		a.handleCallback(ctx, update.CallbackQuery)
		return
	}
	if update != nil && update.InlineQuery != nil {
		a.answerTyped(ctx, update.InlineQuery)
		return
	}
	if update == nil || update.Message == nil {
		return
	}
	message := update.Message
	if !a.masters.authorized(message.From) {
		a.ignore(ctx, message)
		return
	}
	if message.MessageThreadID != 0 {
		ctx = context.WithValue(ctx, messageThreadIDKey{}, message.MessageThreadID)
	}
	chatID := message.Chat.ID
	if message.Document != nil {
		options, ok := documentOptions(message, a.botUsername)
		if !ok {
			return
		}
		a.receiveTorrent(ctx, chatID, message, options)
		return
	}
	// A reply to a picker is a new label, or another folder, which may be a
	// whole path: no command has a second slash.
	if reply := message.ReplyToMessage; reply != nil && message.Text != "" {
		key := screenKey{chatID, reply.ID}
		scr, command := a.screens.get(key), strings.HasPrefix(message.Text, "/")
		switch {
		case scr == nil:
		case scr.picking() && !command:
			a.typedLabel(ctx, chatID, key, scr, message.Text)
			return
		case scr.move != nil && scr.move.folder == "" && (!command || strings.Contains(message.Text[1:], "/")):
			a.typedFolder(ctx, chatID, key, scr, message.Text)
			return
		}
	}
	// Links sent to the bot on their own are for adding, with any options.
	if words := strings.Fields(message.Text); message.Chat.Type == models.ChatTypePrivate && len(words) > 0 && isLink(words[0]) {
		links, directory, label := addOptions(words)
		a.addLinks(ctx, chatID, slices.DeleteFunc(links, func(word string) bool { return !isLink(word) }), directory, label)
		return
	}
	command, args, ok := parseCommand(message, a.botUsername)
	if !ok {
		return
	}

	switch command {
	case "list", "li":
		a.list(ctx, chatID, args)
	case "head", "he":
		a.head(ctx, chatID, args)
	case "tail", "ta":
		a.tail(ctx, chatID, args)
	case "down", "dl":
		a.downs(ctx, chatID)
	case "seeding", "sd":
		a.seeding(ctx, chatID)
	case "paused", "pa":
		a.paused(ctx, chatID)
	case "checking", "ch", "hashing", "ha":
		a.hashing(ctx, chatID)
	case "active", "ac":
		a.active(ctx, chatID)
	case "errors", "er":
		a.errors(ctx, chatID)
	case "unregistered":
		a.unregisteredList(ctx, chatID)
	case "labels":
		a.labels(ctx, chatID, args)
	case "setlabel":
		a.setLabel(ctx, chatID, args)
	case "move", "mv":
		a.moveTorrents(ctx, chatID, args)
	case "sort", "so":
		a.sort(ctx, chatID, args)
	case "leftovers":
		a.leftovers(ctx, chatID)
	case "trackers", "tr":
		a.showGroups(ctx, chatID, "tracker")
	case "retrack":
		a.retrackTorrents(ctx, chatID, args)
	case "traffic":
		a.traffic(ctx, chatID, args)
	case "graph":
		a.graph(ctx, chatID, args)
	case "add", "ad":
		a.add(ctx, chatID, args)
	case "search", "se":
		a.search(ctx, chatID, args)
	case "latest", "la":
		a.latest(ctx, chatID, args)
	case "info", "in":
		a.info(ctx, chatID, args)
	case "stop", "sp":
		a.stop(ctx, chatID, args)
	case "start", "st":
		// Telegram sends /start when someone opens a chat with the bot.
		if len(args) == 0 {
			a.send(ctx, chatID, helpText)
			return
		}
		a.start(ctx, chatID, args)
	case "check", "ck":
		a.check(ctx, chatID, args)
	case "scrub":
		a.scrub(ctx, chatID, args)
	case "announce":
		a.announce(ctx, chatID, args)
	case "stats", "sa":
		a.stats(ctx, chatID)
	case "status":
		a.status(ctx, chatID, args)
	case "speed", "ss":
		a.speed(ctx, chatID)
	case "count", "co":
		a.count(ctx, chatID)
	case "del":
		a.del(ctx, chatID, args)
	case "deldata":
		a.deldata(ctx, chatID, args)
	case "files", "fi":
		a.files(ctx, chatID, args)
	case "get":
		a.get(ctx, chatID, args)
	case "link":
		a.link(ctx, chatID, args)
	case "limit":
		a.limit(ctx, chatID, args)
	case "quiet":
		a.quiet(ctx, chatID, args)
	case "digest":
		a.digest(ctx, chatID, args)
	case "find":
		a.find(ctx, chatID, args)
	case "watch":
		a.watch(ctx, chatID, args)
	case "rules":
		a.rules(ctx, chatID, args)
	case "notify":
		a.notify(ctx, chatID, args)
	case "whoami":
		a.whoami(ctx, chatID, message.From)
	case "help":
		a.send(ctx, chatID, helpText)
	case "version":
		a.getVersion(ctx, chatID)
	case "doctor":
		a.doctor(ctx, chatID)
	default:
		a.send(ctx, chatID, "no such command, try /help")
	}
}

// ignore handles a message from someone who is not a master. The numeric ID
// of each such user who messages the bot privately is logged once, so an
// operator can find the ID to authorize; group members are not logged. While
// the only master is the setup placeholder, the bot also tells them their ID,
// once, since there is nothing yet that a stranger could learn or control.
func (a *application) ignore(ctx context.Context, message *models.Message) {
	if message.From == nil || message.Chat.Type != models.ChatTypePrivate {
		return
	}
	id := message.From.ID
	a.ignoredMu.Lock()
	_, seen := a.ignored[id]
	if !seen && len(a.ignored) < maxIgnoredUsers {
		if a.ignored == nil {
			a.ignored = make(map[int64]struct{})
		}
		a.ignored[id] = struct{}{}
	} else {
		seen = true
	}
	a.ignoredMu.Unlock()
	if seen {
		return
	}
	if a.masters.setup() {
		a.send(ctx, message.Chat.ID, fmt.Sprintf("Your Telegram user ID is %d. Restart rtelegram with RT_MASTERS=%d (or -masters %d), and this account can use the bot.", id, id, id))
	}
	username := ""
	if message.From.Username != "" {
		username = " (@" + message.From.Username + ")"
	}
	a.logger.Printf("[WARN] Telegram user ID %d%s is not a master, so the bot ignores them. To let them in, add %d to RT_MASTERS (or -masters) and restart.",
		id, username, id)
}

// unexpectedArguments explains arguments that are not flags. rtelegram takes
// none, so they are usually a mistyped flag; a lone "-", for one, ends the
// flags, and what follows it is not read as flags.
func unexpectedArguments(args []string) error {
	message := "unexpected arguments: " + strings.Join(args, " ")
	rest := strings.Join(args[1:], " ")
	switch {
	case args[0] == "-" && rest != "":
		message += fmt.Sprintf(`; a lone "-" ends the flags, so %s was not read. Remove the "-"`, rest)
	case strings.HasPrefix(args[0], "–") || strings.HasPrefix(args[0], "—"):
		message += fmt.Sprintf("; %s starts with a long dash rather than a hyphen. Type flags with -, as in -data-root=/path", args[0])
	default:
		message += "; rtelegram takes only flags, such as -data-root=/path"
	}
	return errors.New(message)
}

func (a *application) whoami(ctx context.Context, chatID int64, user *models.User) {
	username := ""
	if user.Username != "" {
		username = " (@" + user.Username + ")"
	}
	a.send(ctx, chatID, fmt.Sprintf("User ID: %d%s\nChat ID: %d\n\nMasters are set by user ID, in RT_MASTERS. Send /notify in a chat to choose its notifications.",
		user.ID, username, chatID))
}

// redactAddress hides the password in an http(s) rTorrent address.
func redactAddress(address string) string {
	if parsed, err := url.Parse(address); err == nil && parsed.User != nil {
		return parsed.Redacted()
	}
	return address
}

func redact(secret, text string) string {
	if secret == "" {
		return text
	}
	return strings.ReplaceAll(text, secret, "[REDACTED]")
}
