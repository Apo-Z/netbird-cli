package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"netbird-cli/config"
	"netbird-cli/internal/client"

	"github.com/spf13/cobra"
)

// OAuth login: sessions are kept per API URL in credentials.json, next to the default config
// file, and refreshed when needed. Precedence: NETBIRD_CLI_TOKEN, login session, config token.

const loginTimeout = 5 * time.Minute

var (
	configuredURL string // API URL from config / env, "" if none
	authSource    string // how requests are authenticated, for "netbird info"
)

func credentialsFile() string {
	return filepath.Join(filepath.Dir(config.ConfigFile), "credentials.json")
}

func loadSessions() (map[string]*client.OAuthSession, error) {
	sessions := map[string]*client.OAuthSession{}
	data, err := os.ReadFile(credentialsFile())
	if errors.Is(err, fs.ErrNotExist) {
		return sessions, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &sessions); err != nil {
		return nil, fmt.Errorf("invalid credentials file %s: %w", credentialsFile(), err)
	}
	return sessions, nil
}

// saveSession stores the session of an API URL, or removes it when session is nil.
func saveSession(apiURL string, session *client.OAuthSession) error {
	sessions, err := loadSessions()
	if err != nil {
		return err
	}
	if session == nil {
		delete(sessions, apiURL)
	} else {
		sessions[apiURL] = session
	}
	data, err := json.MarshalIndent(sessions, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(credentialsFile())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// CreateTemp makes the file 0600; the rename keeps concurrent readers from a partial file.
	tmp, err := os.CreateTemp(dir, "credentials-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), credentialsFile())
}

// sessionAuth returns the Authorization header source of a session, refreshing it on expiry.
func sessionAuth(apiURL string, session *client.OAuthSession) func() (string, error) {
	var mu sync.Mutex
	return func() (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if session.Expired() {
			fresh, err := session.Refresh(context.Background())
			if err != nil {
				// Refresh tokens are single-use: another process may have refreshed first.
				sessions, lerr := loadSessions()
				if lerr != nil || sessions[apiURL] == nil || sessions[apiURL].Expired() {
					return "", fmt.Errorf("login session expired (%w), run \"%s login\"", err, rootCmd.Name())
				}
				fresh = sessions[apiURL]
			} else if err := saveSession(apiURL, fresh); err != nil {
				fmt.Fprintf(os.Stderr, "warning: cannot save the refreshed session: %s\n", err)
			}
			session = fresh
		}
		return "Bearer " + session.Token, nil
	}
}

// newClient builds the API client from the configured credentials. It returns nil, nil when
// there are none.
func newClient(cfg *config.Config) (*client.Client, error) {
	if os.Getenv(config.EnvToken) != "" {
		authSource = "API token (" + config.EnvToken + ")"
		return client.NewNetbirdClient(cfg.Auth.URL, cfg.Auth.Token)
	}
	sessions, err := loadSessions()
	if err != nil {
		return nil, err
	}
	apiURL := client.NormalizeURL(cfg.Auth.URL)
	if session := sessions[apiURL]; session != nil {
		authSource = "login session (" + session.Issuer + ")"
		return client.NewNetbirdClientWithAuth(apiURL, sessionAuth(apiURL, session))
	}
	if cfg.Auth.Token == "" {
		return nil, nil
	}
	authSource = "API token (config file)"
	return client.NewNetbirdClient(cfg.Auth.URL, cfg.Auth.Token)
}

// needsNoAuth reports whether the command line runs a command that works without credentials.
func needsNoAuth(args []string) bool {
	cmd, _, err := rootCmd.Find(args)
	return err == nil && (cmd == loginCmd || cmd == logoutCmd)
}

// loginSettings merges flags, the previous session's settings and the embedded IdP defaults.
func loginSettings(cmd *cobra.Command, apiURL string, previous *client.OAuthSession) (client.OAuthSettings, error) {
	s := client.OAuthSettings{
		Issuer:   apiURL + "/oauth2",
		ClientID: client.DefaultOAuthClientID,
		Scopes:   client.DefaultOAuthScopes,
	}
	flags := cmd.Flags()
	if previous != nil {
		s = previous.OAuthSettings
	} else if ed, _, err := resolveEdition("", apiURL); err == nil && ed == editionCloud &&
		(!flags.Changed("issuer") || !flags.Changed("client-id")) {
		return s, errors.New("NetBird Cloud does not publish an OAuth client for this CLI: pass --issuer and --client-id (and --audience), or use an API token")
	}
	if flags.Changed("issuer") {
		s.Issuer = loginIssuerFlag
	}
	if flags.Changed("client-id") {
		s.ClientID = loginClientIDFlag
	}
	if flags.Changed("audience") {
		s.Audience = loginAudienceFlag
	}
	if flags.Changed("scopes") {
		s.Scopes = loginScopesFlag
	}
	if flags.Changed("use-id-token") {
		s.UseIDToken = loginUseIDTokenFlag
	}
	return s, nil
}

// headless reports whether a browser opened here would not be in front of the user.
func headless() bool {
	if os.Getenv("SSH_CONNECTION") != "" {
		return true
	}
	return runtime.GOOS == "linux" && os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == ""
}

func openBrowser(target string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", target)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", target)
	default:
		cmd = exec.Command("xdg-open", target)
	}
	if cmd.Start() == nil {
		go cmd.Wait()
	}
}

func runLogin(cmd *cobra.Command) error {
	apiURL := client.NormalizeURL(configuredURL)
	if loginURLFlag != "" {
		apiURL = client.NormalizeURL(loginURLFlag)
	}
	if apiURL == "" {
		return errors.New("no API URL configured, pass --url https://your-netbird-instance.example.com")
	}
	sessions, err := loadSessions()
	if err != nil {
		return err
	}
	settings, err := loginSettings(cmd, apiURL, sessions[apiURL])
	if err != nil {
		return err
	}
	if dryRunMsg(fmt.Sprintf("would log in to %s via %s (client %s)", apiURL, settings.Issuer, settings.ClientID)) {
		return nil
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, loginTimeout)
	defer cancel()

	provider, err := client.DiscoverOIDC(ctx, settings.Issuer)
	if err != nil {
		return fmt.Errorf("%w\nhint: if this server uses an external identity provider, pass --issuer and --client-id", err)
	}

	var session *client.OAuthSession
	if loginDeviceFlag || (headless() && !loginNoBrowserFlag && provider.DeviceEndpoint != "") {
		session, err = provider.LoginDevice(ctx, settings, func(d *client.DeviceAuth) {
			target := d.VerificationURIComplete
			if target == "" {
				target = d.VerificationURI
			}
			fmt.Fprintf(os.Stderr, "Open this URL on any device:\n\n  %s\n\nand check the code: %s\n\nWaiting for the login...\n", target, bold(d.UserCode))
		})
	} else {
		session, err = provider.LoginBrowser(ctx, settings, func(authURL string) {
			fmt.Fprintf(os.Stderr, "Log in from your browser. If it does not open, use this URL:\n\n  %s\n\nWaiting for the login...\n", authURL)
			if !loginNoBrowserFlag {
				openBrowser(authURL)
			}
		})
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New("timed out waiting for the login")
	}
	if errors.Is(err, context.Canceled) {
		return errors.New("login cancelled")
	}
	if err != nil {
		return err
	}

	// Only keep a session the API accepts.
	api, err := client.NewNetbirdClientWithAuth(apiURL, func() (string, error) { return "Bearer " + session.Token, nil })
	if err != nil {
		return err
	}
	user, err := api.GetCurrentUser()
	if err != nil {
		return fmt.Errorf("the identity provider accepted the login but the API did not: %w", err)
	}
	if err := saveSession(apiURL, session); err != nil {
		return fmt.Errorf("saving the session: %w", err)
	}

	who := user.Email
	if who == "" {
		who = user.Name
	}
	if who == "" {
		who = user.ID
	}
	fmt.Printf("logged in to %s as %s\n", apiURL, who)
	if session.RefreshToken == "" {
		fmt.Fprintf(os.Stderr, "note: no refresh token was issued, the session ends at %s\n", session.Expiry.Local().Format(time.DateTime))
	}
	if os.Getenv(config.EnvToken) != "" {
		fmt.Fprintf(os.Stderr, "note: %s is set and takes precedence over this session\n", config.EnvToken)
	}
	if client.NormalizeURL(configuredURL) != apiURL {
		created, err := config.CreateWithURL(apiURL)
		if err != nil {
			return fmt.Errorf("saving the API URL: %w", err)
		}
		if !created || os.Getenv(config.EnvURL) != "" || os.Getenv(config.EnvConfigFile) != "" {
			fmt.Fprintf(os.Stderr, "note: to use this server, set auth.url to %s in the config file or %s\n", apiURL, config.EnvURL)
		}
	}
	return nil
}

var loginCmd = &cobra.Command{
	Use:   "login",
	Short: "Log in with your NetBird account (OAuth) instead of an API token",
	Long: `Log in with your NetBird account (OAuth) instead of an API token.

Opens the browser, or shows a code to enter on another device when there is none
(SSH session, no display) or with --device. The session is stored per server and
refreshed automatically; it takes precedence over the token of the config file.

Self-hosted servers with the embedded identity provider need no option. With an
external one, pass the issuer and a public client that allows the redirect URI
http://localhost:53000/ (or the device code flow).`,
	Example: `  netbird login
  netbird login --url https://netbird.example.com
  netbird login --device
  netbird login --issuer https://sso.example.com/realms/netbird --client-id netbird-client --audience netbird-client`,
	Args: cobra.NoArgs,
	Run: func(cmd *cobra.Command, args []string) {
		if err := runLogin(cmd); err != nil {
			exitErr("login", err)
			os.Exit(1)
		}
	},
}

var logoutCmd = &cobra.Command{
	Use:   "logout",
	Short: "Forget the login session of the current server",
	Args:  cobra.NoArgs,
	Run: func(cmd *cobra.Command, args []string) {
		apiURL := client.NormalizeURL(configuredURL)
		if loginURLFlag != "" {
			apiURL = client.NormalizeURL(loginURLFlag)
		}
		sessions, err := loadSessions()
		if err != nil {
			exitErr("logout", err)
			os.Exit(1)
		}
		if sessions[apiURL] == nil {
			fmt.Printf("not logged in to %s\n", apiURL)
			return
		}
		if dryRunMsg("would forget the login session of " + apiURL) {
			return
		}
		if err := saveSession(apiURL, nil); err != nil {
			exitErr("logout", err)
			os.Exit(1)
		}
		fmt.Printf("logged out of %s\n", apiURL)
	},
}

func init() {
	rootCmd.AddCommand(loginCmd, logoutCmd)

	loginCmd.Flags().StringVar(&loginURLFlag, "url", "", "API URL (default: the configured one)")
	loginCmd.Flags().BoolVar(&loginDeviceFlag, "device", false, "Use the device code flow (log in from another device)")
	loginCmd.Flags().BoolVar(&loginNoBrowserFlag, "no-browser", false, "Print the login URL without opening a browser")
	loginCmd.Flags().StringVar(&loginIssuerFlag, "issuer", "", "OIDC issuer (default: <url>/oauth2, the embedded identity provider)")
	loginCmd.Flags().StringVar(&loginClientIDFlag, "client-id", "", "OAuth client ID (default: "+client.DefaultOAuthClientID+")")
	loginCmd.Flags().StringVar(&loginAudienceFlag, "audience", "", "Audience to request, if the identity provider needs one")
	loginCmd.Flags().StringVar(&loginScopesFlag, "scopes", "", "Space-separated scopes (default: \""+client.DefaultOAuthScopes+"\")")
	loginCmd.Flags().BoolVar(&loginUseIDTokenFlag, "use-id-token", false, "Send the ID token to the API instead of the access token")
	loginCmd.MarkFlagsMutuallyExclusive("device", "no-browser")

	logoutCmd.Flags().StringVar(&loginURLFlag, "url", "", "API URL (default: the configured one)")
}
