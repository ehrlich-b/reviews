package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ehrlich-b/reviews/internal/auth"
	"github.com/ehrlich-b/reviews/internal/db"
	"github.com/ehrlich-b/reviews/internal/giteaapi"
	"github.com/ehrlich-b/reviews/internal/jira"
	"github.com/ehrlich-b/reviews/internal/nag"
	"github.com/ehrlich-b/reviews/internal/offday"
	"github.com/ehrlich-b/reviews/internal/server"
	"github.com/ehrlich-b/reviews/internal/slack"
	"github.com/ehrlich-b/reviews/internal/stats"
	reviewsync "github.com/ehrlich-b/reviews/internal/sync"
)

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "sync":
			syncCmd(os.Args[2:])
			return
		case "import-seed":
			importSeedCmd(os.Args[2:])
			return
		case "chunk":
			os.Exit(chunkCmd(os.Args[2:]))
		}
	}
	serveCmd()
}

func serveCmd() {
	port := flag.Int("port", 8080, "HTTP port")
	dbPath := flag.String("db", defaultDBPath(), "SQLite database path")
	flag.Parse()

	store, err := db.Open(*dbPath)
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer store.Close()

	siteIdentity()

	// The service reads only the GitHub mirror on Gitea; it holds no GitHub credential.
	syncer := newSyncer(store)
	if syncer == nil {
		log.Printf("GITEA_URL or GITEA_TOKEN not set: serving what the database has, no sync")
	}

	// Jira integration (optional)
	var jiraClient *jira.Client
	jiraBaseURL := os.Getenv("JIRA_BASE_URL")
	jiraEmail := os.Getenv("JIRA_EMAIL")
	jiraToken := os.Getenv("JIRA_TOKEN")
	if jiraBaseURL != "" && jiraEmail != "" && jiraToken != "" {
		jiraClient = jira.NewClient(jiraBaseURL, jiraEmail, jiraToken)
		log.Printf("jira integration enabled (%s)", jiraBaseURL)
		if syncer != nil {
			syncer.SetJiraClient(jiraClient)
		}
	}

	// Slack client (optional)
	var slackClient *slack.Client
	if slackToken := os.Getenv("SLACK_BOT_TOKEN"); slackToken != "" {
		slackClient = slack.NewClient(slackToken)
		log.Printf("slack client configured")
	}

	nagThresholdDays := 7
	if v := os.Getenv("NAG_THRESHOLD_DAYS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			nagThresholdDays = n
		}
	}

	nagSettings, err := nag.ParseSettings(os.Getenv("NAG_MODE"), os.Getenv("NAG_ENABLED"), os.Getenv("NAG_DRY_RUN"),
		os.Getenv("NAG_LIVE_ALLOWLIST"), os.Getenv("NAG_ADMIN_LOGIN"))
	if err != nil {
		log.Printf("%v; the nag stays off", err)
	}
	if nagSettings.Cadence, err = nag.ParseCadence(os.Getenv("NAG_CADENCE")); err != nil {
		log.Printf("nag: %v", err)
	}
	nagSettings.RedirectSlackID = strings.TrimSpace(os.Getenv("NAG_REDIRECT_SLACK_ID"))
	nagSettings.PublicURL = strings.TrimSpace(os.Getenv("PUBLIC_URL"))
	nagSettings.TeamsOff = nag.ParseTeamsOff(os.Getenv("NAG_TEAMS_OFF"))
	if len(nagSettings.TeamsOff) > 0 {
		log.Printf("nag: NAG_TEAMS_OFF=%s: those teams don't count for teammates-first routing", os.Getenv("NAG_TEAMS_OFF"))
	}
	slackMappings, err := nag.ParseMappings(os.Getenv("SLACK_MAPPINGS"))
	if err != nil {
		// Fail closed without taking the dashboard down: nobody is mapped from site settings until it's fixed.
		log.Printf("SLACK_MAPPINGS: %v; using no mappings from it", err)
		slackMappings = nil
	}
	log.Printf("nag: NAG_MODE=%s NAG_CADENCE=%s, %d Slack mappings from SLACK_MAPPINGS", nagSettings.Mode, nagSettings.Cadence, len(slackMappings))
	if strings.TrimSpace(os.Getenv("NAG_ENABLED")) == "true" && strings.TrimSpace(os.Getenv("NAG_MODE")) == "" {
		log.Printf("nag: NAG_ENABLED=true no longer turns the nag on; it is off until NAG_MODE is set")
	}

	postedSince, err := parseSince(os.Getenv("NAG_REVIEWS_SINCE"))
	if err != nil {
		log.Printf("NAG_REVIEWS_SINCE: %v; the nag plans no PR until it's fixed", err)
	}

	cfg := server.Config{
		AdminEmails:      splitList(os.Getenv("ADMIN_EMAILS")),
		LinkKey:          os.Getenv("NAG_LINK_KEY"),
		SlackClient:      slackClient,
		Nag:              nagSettings,
		NagThresholdDays: nagThresholdDays,
		NagBoosts:        os.Getenv("NAG_BOOSTS"),
		PolicyRepos:      splitList(os.Getenv("NAG_POLICY_REPOS")),
		JiraBaseURL:      jiraBaseURL,
		PublicURL:        os.Getenv("PUBLIC_URL"),
		RiskTiersPath:    os.Getenv("RISK_TIERS_PATH"),
		SlackMappings:    slackMappings,
		DigestLeads:      splitList(os.Getenv("DIGEST_LEADS")),
		ApprovedLane:     splitList(os.Getenv("APPROVED_LANE_REPOS")),
		PostedFile:       strings.TrimSpace(os.Getenv("NAG_REVIEWS_POSTED_FILE")),
		PostedSince:      postedSince,
		ReviewsChannel:   strings.TrimSpace(os.Getenv("NAG_REVIEWS_CHANNEL")),
		ChunkResultsDir:  strings.TrimSpace(os.Getenv("CHUNK_RESULTS_DIR")),
		ResultsAPIToken:  os.Getenv("RESULTS_API_TOKEN"),
		SignIn: auth.Config{ClientID: os.Getenv("GOOGLE_CLIENT_ID"), ClientSecret: os.Getenv("GOOGLE_CLIENT_SECRET"),
			Domain: os.Getenv("ALLOWED_EMAIL_DOMAIN"), PublicURL: os.Getenv("PUBLIC_URL"), Issuer: os.Getenv("GOOGLE_ISSUER")},
	}
	if os.Getenv("ADMIN_TOKEN") != "" {
		log.Printf("ADMIN_TOKEN is no longer used: admins sign in with Google, and ADMIN_EMAILS says who they are. It signed the links in DMs too: set NAG_LINK_KEY to its value to keep the ones already sent working")
	}
	if os.Getenv("RESULTS_KICK_TOKEN") != "" {
		log.Printf("RESULTS_KICK_TOKEN is no longer used: people kick reviews by signing in")
	}
	if v := strings.TrimSpace(os.Getenv("RESULTS_KICKS_PER_DAY")); v != "" {
		if cfg.KicksPerDay, err = strconv.Atoi(v); err != nil || cfg.KicksPerDay < 1 {
			log.Printf("RESULTS_KICKS_PER_DAY=%q is not a number above 0; using the default", v)
			cfg.KicksPerDay = 0
		}
	}
	// Team channels: each read like #reviews, from its own start date; a PR posted there and not in
	// #reviews is that team's rotation PR. A malformed list reads no team channel.
	if cfg.TeamChannels, err = nag.ParseTeamChannels(os.Getenv("NAG_TEAM_CHANNELS")); err != nil {
		log.Printf("%v; reading no team channel until it's fixed", err)
	}
	if len(cfg.TeamChannels) > 0 {
		if cfg.TeamChannelsSince, err = parseSince(os.Getenv("NAG_TEAM_CHANNELS_SINCE")); err != nil {
			log.Printf("NAG_TEAM_CHANNELS_SINCE: %v; no team rotation is planned until it's fixed", err)
		}
		for _, tc := range cfg.TeamChannels {
			log.Printf("nag: reading %s (%s) for team %q from %s into team_posted", tc.Tag, tc.Channel, tc.Team, cfg.TeamChannelsSince.Format(time.RFC3339))
		}
	}
	if cfg.ReviewsChannel != "" {
		log.Printf("nag: reading #reviews (%s) from %s into reviews_posted", cfg.ReviewsChannel, postedSince.Format(time.RFC3339))
		if slackClient == nil {
			log.Printf("nag: NAG_REVIEWS_CHANNEL is set but SLACK_BOT_TOKEN isn't: the #reviews gate stays closed")
		}
	}

	srv := server.New(store, syncer, parseOrgs(), cfg)

	log.Printf("listening on :%d (db: %s)", *port, *dbPath)
	log.Fatal(http.ListenAndServe(fmt.Sprintf(":%d", *port), srv))
}

func syncCmd(args []string) {
	fs := flag.NewFlagSet("sync", flag.ExitOnError)
	dbPath := fs.String("db", defaultDBPath(), "SQLite database path")
	verbose := fs.Bool("verbose", false, "per-repo detail")
	fs.Parse(args)

	store, err := db.Open(*dbPath)
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer store.Close()

	siteIdentity()
	syncer := newSyncer(store)
	if syncer == nil {
		log.Fatal("GITEA_URL, GITEA_TOKEN and GITHUB_ORGS are required")
	}
	syncer.SetHistoryRepos(splitList(os.Getenv("NAG_POLICY_REPOS")))

	// Wire Jira if configured
	jiraBaseURL := os.Getenv("JIRA_BASE_URL")
	jiraEmail := os.Getenv("JIRA_EMAIL")
	jiraToken := os.Getenv("JIRA_TOKEN")
	if jiraBaseURL != "" && jiraEmail != "" && jiraToken != "" {
		syncer.SetJiraClient(jira.NewClient(jiraBaseURL, jiraEmail, jiraToken))
	}

	sum, err := syncer.Run(*verbose, parseOrgs())
	if err != nil {
		log.Fatalf("sync: %v", err)
	}

	fmt.Printf("%d PRs across %d repos: %d needs review, %d author's court, %d approved, %d skipped; %d Gitea requests\n",
		sum.Total, sum.Repos, sum.NeedsReview, sum.AuthorCourt, sum.Approved, sum.Skipped, sum.Requests)
}

// newSyncer reads GITEA_ORG (default github) on GITEA_URL with GITEA_TOKEN, standing for the GitHub org its repos
// mirror (the first of GITHUB_ORGS). GITEA_MIRROR_BOT, the mirror bot's Gitea login, is then required: without it
// the bot's comments would count as reviews. nil when Gitea or the org isn't configured.
func newSyncer(store *db.Store) *reviewsync.Syncer {
	base, token := os.Getenv("GITEA_URL"), os.Getenv("GITEA_TOKEN")
	if base == "" || token == "" {
		return nil
	}
	bot := os.Getenv("GITEA_MIRROR_BOT")
	if bot == "" {
		log.Fatal("GITEA_MIRROR_BOT is required with GITEA_URL: the Gitea login of the bot that mirrors GitHub PRs, which also prefixes its markers; refusing to start")
	}
	reviewsync.SetBridge(bot)
	orgs := parseOrgs()
	if len(orgs) == 0 {
		log.Printf("sync: GITHUB_ORGS is empty; no sync")
		return nil
	}
	ghOrg := orgs[0]
	return reviewsync.New(giteaapi.NewClient(base, token), store, envOr("GITEA_ORG", "github"), ghOrg)
}

// importSeedCmd loads the one-time history seed (tools/github-pass seed): PR records from before the mirror began
// and PRs closed since, which Gitea can't give. Re-running it is harmless.
func importSeedCmd(args []string) {
	fs := flag.NewFlagSet("import-seed", flag.ExitOnError)
	dbPath := fs.String("db", defaultDBPath(), "SQLite database path")
	fs.Parse(args)
	if fs.NArg() != 1 {
		log.Fatal("usage: reviews import-seed [--db PATH] FILE")
	}
	store, err := db.Open(*dbPath)
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer store.Close()
	siteIdentity()
	n, err := reviewsync.ImportSeed(store, fs.Arg(0), splitList(os.Getenv("NAG_POLICY_REPOS")))
	if err != nil {
		log.Fatalf("import seed: %v", err)
	}
	fmt.Printf("imported %d PRs\n", n)
}

func parseOrgs() []string {
	if orgs := loadConfig(); len(orgs) > 0 {
		return orgs
	}
	return splitList(os.Getenv("GITHUB_ORGS"))
}

func splitList(v string) []string {
	var out []string
	for _, o := range strings.Split(v, ",") {
		if o = strings.TrimSpace(o); o != "" {
			out = append(out, o)
		}
	}
	return out
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func loadConfig() []string {
	home, _ := os.UserHomeDir()
	f, err := os.Open(filepath.Join(home, ".reviews", "config.json"))
	if err != nil {
		return nil
	}
	defer f.Close()
	var cfg struct {
		Org string `json:"org"`
	}
	if err := json.NewDecoder(f).Decode(&cfg); err != nil {
		log.Printf("parse config.json: %v", err)
		return nil
	}
	if cfg.Org != "" {
		return []string{cfg.Org}
	}
	return nil
}

func defaultDBPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".reviews", "reviews.db")
}

// siteIdentity reads the site's logins from the environment: none has a default in code. BOT_LOGINS (site bots),
// BRIDGE_APP_LOGIN (the Gitea bridge's GitHub app), BRIDGE_LOGIN_MAP (gitea=github) and LOGIN_ALIASES (old=new: one
// person's two logins, for the review-load numbers). Each one missing is logged.
func siteIdentity() {
	if err := siteHolidays(os.Getenv("NAG_HOLIDAYS")); err != nil {
		log.Fatalf("%v; refusing to start", err)
	}
	reviewsync.SetIdentity(os.Getenv("BOT_LOGINS"), os.Getenv("BRIDGE_LOGIN_MAP"))
	reviewsync.SetBridgeApp(os.Getenv("BRIDGE_APP_LOGIN"))
	stats.SetAliases(os.Getenv("LOGIN_ALIASES"))
	var missing []string
	for _, k := range []string{"BOT_LOGINS", "BRIDGE_APP_LOGIN", "BRIDGE_LOGIN_MAP", "LOGIN_ALIASES", "NAG_POLICY_REPOS", "NAG_ADMIN_LOGIN", "PUBLIC_URL", "GITHUB_ORGS"} {
		if strings.TrimSpace(os.Getenv(k)) == "" {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		log.Printf("site settings not set (no defaults in code): %s", strings.Join(missing, " "))
	}
}

// parseSince reads NAG_REVIEWS_SINCE: a date (midnight New York) or an RFC 3339 time. An unparseable value is
// the far future, so the #reviews gate admits nothing rather than everything.
func parseSince(v string) (time.Time, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}, nil
	}
	if t, err := time.ParseInLocation("2006-01-02", v, nag.Location("")); err == nil {
		return t, nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC), fmt.Errorf("want 2006-01-02 or RFC 3339, got %q", v)
	}
	return t, nil
}

// siteHolidays reads NAG_HOLIDAYS: company holidays, YYYY-MM-DD, comma-separated, treated exactly like a
// Saturday by each person's local date. Empty is none. A malformed date is an error and the service refuses to start:
// running without a holiday it was given would DM people on it.
func siteHolidays(v string) error {
	days, err := offday.Parse(v)
	if err != nil {
		return err
	}
	offday.Set(days)
	if len(days) == 0 {
		log.Printf("nag: NAG_HOLIDAYS not set: no company holidays")
	} else {
		log.Printf("nag: NAG_HOLIDAYS: %d company holidays: %s", len(days), strings.Join(days, ","))
	}
	return nil
}
