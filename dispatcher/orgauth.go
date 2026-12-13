package dispatcher

import (
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/bartixcloud/runner-broker/appauth"
)

const (
	envSpiegelAppEnv = "AKD_SPIEGEL_APP_ENV"
	envSpiegelAppKey = "AKD_SPIEGEL_APP_KEY"

	defaultSpiegelAppEnv = "/etc/akd-spiegel/app.env"
	defaultSpiegelAppKey = "/etc/akd-spiegel/app.pem"

	envReaktorAppEnv = "AKD_REAKTOR_DISPATCH_APP_ENV"
	envReaktorAppKey = "AKD_REAKTOR_DISPATCH_APP_KEY"

	defaultReaktorAppEnv = "/etc/akd-reaktor-dispatch/app.env"
	defaultReaktorAppKey = "/etc/akd-reaktor-dispatch/app.pem"
)

// OrgAuth names the two files that hold the akd-spiegel App's credentials: an env
// file with BCX_APP_ID=<numeric id> and the RSA private key. The environment carries
// the paths, never a value, so neither the key nor the id can show up in a process
// listing or a log line of this daemon.
type OrgAuth struct {
	AppEnvFile string
	KeyFile    string
	// ReaktorAppEnvFile and ReaktorKeyFile are the same pair for the reaktor dispatch App
	// (actions: write on the reaktor repo only). Empty unless WithReaktor filled them.
	ReaktorAppEnvFile string
	ReaktorKeyFile    string
}

// LoadOrgAuth reads the two paths through getenv; unset or empty means the default.
func LoadOrgAuth(getenv func(string) string) (OrgAuth, error) {
	auth := OrgAuth{
		AppEnvFile: orDefault(getenv(envSpiegelAppEnv), defaultSpiegelAppEnv),
		KeyFile:    orDefault(getenv(envSpiegelAppKey), defaultSpiegelAppKey),
	}
	if !filepath.IsAbs(auth.AppEnvFile) {
		return OrgAuth{}, fmt.Errorf("%s must be an absolute path", envSpiegelAppEnv)
	}
	if !filepath.IsAbs(auth.KeyFile) {
		return OrgAuth{}, fmt.Errorf("%s must be an absolute path", envSpiegelAppKey)
	}
	return auth, nil
}

// WithReaktor adds the reaktor dispatch App's two paths, read through getenv like the
// mirror's. Only an instance whose org section has a reaktor calls it, so garbage in
// these variables never stops an instance without the reaktor.
func (a OrgAuth) WithReaktor(getenv func(string) string) (OrgAuth, error) {
	a.ReaktorAppEnvFile = orDefault(getenv(envReaktorAppEnv), defaultReaktorAppEnv)
	a.ReaktorKeyFile = orDefault(getenv(envReaktorAppKey), defaultReaktorAppKey)
	if !filepath.IsAbs(a.ReaktorAppEnvFile) {
		return OrgAuth{}, fmt.Errorf("%s must be an absolute path", envReaktorAppEnv)
	}
	if !filepath.IsAbs(a.ReaktorKeyFile) {
		return OrgAuth{}, fmt.Errorf("%s must be an absolute path", envReaktorAppKey)
	}
	return a, nil
}

// tokenSource builds the installation-token source for the mirror repo and proves at
// start that both files work: the id parses, and the key signs a JWT (no network
// involved). The App id is read from the file only; the process environment's
// BCX_APP_ID belongs to the bartixcloud App. Errors name paths, never contents.
func (a OrgAuth) tokenSource(installation int) (TokenSource, error) {
	return appTokenSource(a.AppEnvFile, a.KeyFile, installation)
}

// reaktorTokenSource is tokenSource for the reaktor dispatch App; without its paths
// (WithReaktor was not called) it fails instead of guessing.
func (a OrgAuth) reaktorTokenSource(installation int) (TokenSource, error) {
	if a.ReaktorAppEnvFile == "" || a.ReaktorKeyFile == "" {
		return nil, errors.New("the reaktor dispatch App credentials are not configured")
	}
	return appTokenSource(a.ReaktorAppEnvFile, a.ReaktorKeyFile, installation)
}

func appTokenSource(envFile, keyFile string, installation int) (TokenSource, error) {
	appID, err := appauth.AppIDFromFile(envFile)
	if err != nil {
		return nil, err
	}
	if _, err := appauth.AppJWT(appID, keyFile, time.Now().Unix()); err != nil {
		return nil, err
	}
	return appauth.NewInstallationToken(appID, installation, keyFile), nil
}

// NewOrgServer is NewServer for an instance whose table has an org section: it wires
// the production runner (real processes, GitHub API with the akd-spiegel App's
// installation token) and fails the start on any credential problem.
func NewOrgServer(cfg Config, table Table, auth OrgAuth, log *slog.Logger) (*Server, error) {
	if table.Org == nil {
		return nil, errors.New("NewOrgServer needs a table with an org section")
	}
	tokens, err := auth.tokenSource(table.Org.SpiegelInstallation)
	if err != nil {
		return nil, fmt.Errorf("org credentials: %w", err)
	}
	srv, err := newServer(cfg, table, log)
	if err != nil {
		return nil, err
	}
	srv.Org = &OrgRunner{
		Cfg: *table.Org,
		Cmd: ExecOutputRunner{},
		Workflows: &GitHubWorkflowDispatcher{
			APIBase: appauth.GHAPI, Repo: table.Org.SpiegelRepo, Ref: table.Org.SpiegelRef, Tokens: tokens,
		},
		Log: srv.Log,
	}
	if table.Org.Reaktor != nil {
		rtokens, err := auth.reaktorTokenSource(table.Org.Reaktor.Installation)
		if err != nil {
			srv.Close()
			return nil, fmt.Errorf("reaktor credentials: %w", err)
		}
		srv.Org.Reaktor = &GitHubWorkflowDispatcher{
			APIBase: appauth.GHAPI, Repo: table.Org.Reaktor.Repo, Ref: table.Org.Reaktor.Ref, Tokens: rtokens,
		}
	}
	return srv, nil
}
