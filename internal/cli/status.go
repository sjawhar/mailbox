package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/sjawhar/mailbox/internal/auth"
	"github.com/sjawhar/mailbox/internal/gmail"
	"github.com/sjawhar/mailbox/internal/gmailmcp"
	"github.com/sjawhar/mailbox/internal/render"
)

func runStatus(cc *cmdCtx, args []string) int {
	cf := cc.flags("status")
	date := cf.fs.String("date", "", "Pacific date (YYYY-MM-DD) of the MCP request count")
	pos, next, done, code := cc.parse(cf, args)
	if done || code != 0 {
		return code
	}
	if err := requireArity(pos, 0, 0, "status"); err != nil {
		return next.failUsage(err)
	}
	requestDate := gmailmcp.PacificDate(time.Now())
	if *date != "" {
		if _, err := time.Parse(time.DateOnly, *date); err != nil {
			return next.failUsage(fmt.Errorf("--date must be a date in YYYY-MM-DD form, got %q", *date))
		}
		requestDate = *date
	}

	if err := next.loadConfig(); err != nil {
		return next.runtimeError("", nil, err)
	}

	accounts, err := next.statusAccounts()
	if err != nil {
		return next.runtimeError("", nil, err)
	}

	pinned := os.Getenv("MAILBOX_TOKEN") != ""
	output := statusOutput{
		Config:   next.cfg.Path,
		Accounts: make([]statusAccount, 0, len(accounts)),
		OK:       true,
	}
	usage := &gmailmcp.Usage{}
	fail := func(row statusAccount, err error) {
		row.Error = err.Error()
		output.OK = false
		next.writeStatusError(row.Name, err)
		output.Accounts = append(output.Accounts, row)
	}
	var diagnosticSources []*auth.Source
	for _, acct := range accounts {
		row := statusAccount{
			Name:    acct.Name,
			Default: next.isDefaultAccount(acct),
			Backend: string(acct.Backend),
			Read:    statusSourceOutput(acct.Read),
			Write:   statusSourceOutput(acct.Write),
			Pinned:  pinned,
		}
		mcp := acct.Backend == auth.BackendMCP
		if mcp {
			// The MCP server has no profile tool, and status makes no MCP
			// call: the account's addresses and request count are local.
			row.Addresses = acct.Addresses
			count, err := usage.Count(acct.Name, requestDate)
			if err != nil {
				fail(row, err)
				continue
			}
			row.MCPRequests = &statusRequests{Date: requestDate, Count: count}
		}
		source := auth.NewSource(next.cfg, acct)

		if _, err := source.Resolve(context.Background(), auth.BatchAcquirer(next.cfg, acct, auth.ClassRead)); err != nil {
			row.Cache = cacheOutput(source.CacheState())
			fail(row, err)
			continue
		}
		diagnosticSources = append(diagnosticSources, source)
		row.Route = string(source.LastRoute())
		row.Cache = cacheOutput(source.CacheState())
		if mcp {
			output.Accounts = append(output.Accounts, row)
			continue
		}

		client := gmail.NewClient(gmail.ClientConfig{
			Read:    source.ReadCredentials(auth.BatchAcquirer(next.cfg, acct, auth.ClassRead)),
			Account: acct.Name,
		})
		profile, err := client.GetProfile(context.Background())
		if err != nil {
			row.Profile.message = "unavailable"
			fail(row, err)
			continue
		}
		row.Profile.Email = profile.EmailAddress
		output.Accounts = append(output.Accounts, row)
	}

	switch next.format() {
	case FormatText:
		next.writeStatus(next.stdout, output)
	default:
		if err := next.writeMachine(output); err != nil {
			return next.runtimeError("", nil, wrapError("write JSON", err))
		}
	}
	for _, source := range diagnosticSources {
		next.emitCredentialDiagnostic(source, auth.ClassRead)
	}
	if output.OK {
		return 0
	}
	return 1
}

func (cc *cmdCtx) statusAccounts() ([]*auth.AccountConfig, error) {
	if cc.accountFlag == "" && os.Getenv("MAILBOX_ACCOUNT") == "" {
		return cc.cfg.Accounts, nil
	}
	acct, err := cc.cfg.ResolveAccount(cc.accountFlag)
	if err != nil {
		return nil, err
	}
	return []*auth.AccountConfig{acct}, nil
}

func (cc *cmdCtx) isDefaultAccount(acct *auth.AccountConfig) bool {
	return acct.Name == cc.cfg.DefaultAccount || (cc.cfg.DefaultAccount == "" && len(cc.cfg.Accounts) == 1)
}

func (cc *cmdCtx) writeStatusError(account string, err error) {
	fmt.Fprintf(cc.stderr, "mailbox: account %s: %s\n", render.SanitizeTerminal(account), render.SanitizeTerminal(err.Error()))
}

type statusOutput struct {
	Config   string          `json:"config"`
	Accounts []statusAccount `json:"accounts"`
	OK       bool            `json:"ok"`
}

type statusAccount struct {
	Name    string        `json:"name"`
	Default bool          `json:"default"`
	Backend string        `json:"backend"`
	Read    statusSource  `json:"read"`
	Write   statusSource  `json:"write"`
	Route   string        `json:"route"`
	Cache   statusCache   `json:"cache"`
	Profile statusProfile `json:"profile"`
	// Addresses and MCPRequests describe a backend "mcp" account, whose
	// addresses come from config in place of the Gmail profile.
	Addresses   []string        `json:"addresses,omitempty"`
	MCPRequests *statusRequests `json:"mcp_requests,omitempty"`
	Pinned      bool            `json:"pinned"`
	Error       string          `json:"error"`
}

// statusRequests is an MCP account's request cost on one Pacific date.
type statusRequests struct {
	Date  string `json:"date"`
	Count int    `json:"count"`
}

type statusSource struct {
	Kind        string `json:"kind"`
	Argv0       string `json:"argv0,omitempty"`
	Interactive bool   `json:"interactive"`
	Label       string `json:"label,omitempty"`
}

type statusCache struct {
	Path   string `json:"path"`
	Exists bool   `json:"exists"`
	Valid  bool   `json:"valid"`
	Expiry string `json:"expiry,omitempty"`
}

type statusProfile struct {
	Email   string `json:"email"`
	message string
}

func statusSourceOutput(source *auth.CredentialSource) statusSource {
	if source == nil {
		return statusSource{Kind: "none"}
	}
	output := statusSource{Kind: string(source.Kind), Interactive: source.Interactive}
	if source.Kind == auth.SourceCmd {
		output.Argv0 = source.Argv0
		output.Label = source.Label
	}
	return output
}

func cacheOutput(cache auth.CacheState) statusCache {
	output := statusCache{Path: cache.Path, Exists: cache.Exists, Valid: cache.Valid}
	if !cache.Expiry.IsZero() {
		output.Expiry = cache.Expiry.UTC().Format(time.RFC3339)
	}
	return output
}

func (cc *cmdCtx) writeStatus(output io.Writer, report statusOutput) {
	configPath := report.Config
	if configPath == "" {
		configPath = "<none>"
	}
	fmt.Fprintf(output, "config: %s\n", render.SanitizeTerminal(configPath))
	for _, account := range report.Accounts {
		name := render.SanitizeTerminal(account.Name)
		if account.Default {
			fmt.Fprintf(output, "account: %s (default)\n", name)
		} else {
			fmt.Fprintf(output, "account: %s\n", name)
		}
		fmt.Fprintf(output, "  backend: %s\n", render.SanitizeTerminal(account.Backend))
		writeStatusSource(output, "read", account.Read)
		writeStatusSource(output, "write", account.Write)
		route := account.Route
		if route == "" {
			route = "unavailable"
		}
		fmt.Fprintf(output, "  route: %s\n", route)
		writeStatusCache(output, account.Cache)
		switch {
		case account.Backend == string(auth.BackendMCP):
			fmt.Fprintf(output, "  addresses: %s\n", render.SanitizeTerminal(strings.Join(account.Addresses, ", ")))
			if account.MCPRequests != nil {
				fmt.Fprintf(output, "  mcp_requests: %d on %s (Pacific)\n", account.MCPRequests.Count, account.MCPRequests.Date)
			}
		case account.Profile.Email != "":
			fmt.Fprintf(output, "  profile: %s\n", render.SanitizeTerminal(account.Profile.Email))
		case account.Profile.message != "":
			fmt.Fprintf(output, "  profile: %s\n", render.SanitizeTerminal(account.Profile.message))
		default:
			fmt.Fprintln(output, "  profile: unavailable")
		}
		if account.Error != "" && account.Profile.message == "" {
			fmt.Fprintf(output, "  error: %s\n", render.SanitizeTerminal(account.Error))
		}
	}
	if len(report.Accounts) > 0 && report.Accounts[0].Pinned {
		fmt.Fprintln(output, "note: MAILBOX_TOKEN pins one identity for all accounts")
	}
}

func writeStatusSource(output io.Writer, class string, source statusSource) {
	switch source.Kind {
	case "cmd":
		interactive := "non-interactive"
		if source.Interactive {
			interactive = "interactive"
		}
		fmt.Fprintf(output, "  %s: cmd %s (%s)", class, render.SanitizeTerminal(source.Argv0), interactive)
		if source.Label != "" {
			fmt.Fprintf(output, " label %q", render.SanitizeTerminal(source.Label))
		}
		fmt.Fprintln(output)
	case "env":
		fmt.Fprintf(output, "  %s: env\n", class)
	default:
		fmt.Fprintf(output, "  %s: not configured\n", class)
	}
}

func writeStatusCache(output io.Writer, cache statusCache) {
	switch {
	case cache.Valid:
		fmt.Fprintf(output, "  cache: valid until %s\n", cache.Expiry)
	case cache.Exists:
		fmt.Fprintf(output, "  cache: expired %s\n", cache.Expiry)
	default:
		fmt.Fprintln(output, "  cache: absent")
	}
}
