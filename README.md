# bugrep

[![CI](https://github.com/ricardobranco777/bugrep/actions/workflows/ci.yml/badge.svg)](https://github.com/ricardobranco777/bugrep/actions/workflows/ci.yml)

A CLI that searches Bugzilla, Jira, Redmine, GitHub, GitLab, Gitea/Forgejo,
Launchpad and Debian BTS (Debbugs) issues through one interface. It searches
every configured tracker at once by default, merging and sorting the results
into one list.

## Install

```sh
go install github.com/ricardobranco777/bugrep/cmd/bugrep@latest
```

Or download the latest release binary (no version needed; also available for `darwin` and `arm64`, and as `bugrep_windows_<arch>.exe`):

```sh
curl -fLo bugrep https://github.com/ricardobranco777/bugrep/releases/latest/download/bugrep_linux_amd64
chmod +x bugrep
```

Or build from a clone:

```sh
make build          # ./bugrep
make install        # into $(go env GOPATH)/bin
```

Or run the container image (published on every `master` push as `:master`, and on every release as `:vX.Y.Z` and `:latest`):

```sh
docker run --rm -v ~/.config/bugrep:/config/bugrep:ro,z \
  ghcr.io/ricardobranco777/bugrep:latest search "kernel panic" -s open
```

The config file needs to be mounted in, as shown above (or point `BUGREP_CONFIG` at wherever you mount it instead); `open` won't work in a container, since there's no browser to hand a URL to.

## Quick start

```sh
bugrep config init          # write a default config for the open Linux distro trackers to $XDG_CONFIG_HOME/bugrep/config.toml
$EDITOR ~/.config/bugrep/config.toml
bugrep trackers list
bugrep trackers test
bugrep search "kernel panic" -s open
bugrep show rhbz#2234567 --comments
bugrep open gh#owner/repo#42
```

Run `bugrep <command> --help` for the full flag reference.

## Configuration

The config file is TOML, at `$XDG_CONFIG_HOME/bugrep/config.toml` by default
(override with `--config` or `$BUGREP_CONFIG`). Every tracker instance gets
its own `[trackers.<name>]` section, and you can configure several instances
of the same backend type (e.g. two separate Bugzilla sites).

```toml
default_trackers = ["rhbz", "gh"]   # used when -t isn't given; otherwise every configured tracker is searched

[defaults]
state = "open"

[trackers.rhbz]
type = "bugzilla"
url = "https://bugzilla.redhat.com"
api_key_env = "RHBZ_API_KEY"        # optional: public bugs work anonymously
concurrency = 8                     # optional: result pages fetched at once (default 4)

[trackers.jira-work]
type = "jira"
url = "https://example.atlassian.net"
flavor = "cloud"                    # "cloud" or "server" (Data Center = "server")
user = "me@example.com"
token_env = "JIRA_TOKEN"

[trackers.redmine]
type = "redmine"
url = "https://redmine.example.org"
api_key_env = "REDMINE_API_KEY"

[trackers.gh]
type = "github"
url = "https://api.github.com"      # or a GitHub Enterprise URL
token_env = "GITHUB_TOKEN"
orgs = ["myorg"]                    # at least one of orgs/repos is required
repos = ["otherowner/repo"]

[trackers.gl]
type = "gitlab"
url = "https://gitlab.com"
token_env = "GITLAB_TOKEN"
groups = ["mygroup"]                # at least one of groups/projects is required
projects = ["other/project"]

[trackers.codeberg]
type = "forgejo"                    # or "gitea"; both share one implementation
url = "https://codeberg.org"
token_env = "CODEBERG_TOKEN"
orgs = ["someorg"]

[trackers.lp-ubuntu]
type = "launchpad"
url = "https://api.launchpad.net/1.0"
targets = ["ubuntu/+source/linux"]  # a distro, a distro source package, or a project; at least one is required

[trackers.debian]
type = "bts"                        # or "debbugs"; both share one implementation
url = "https://bugs.debian.org"     # or a direct .../cgi-bin/soap.cgi endpoint
user = "me@debian.org"              # optional: your email (resolves "me", default owner/maintainer scope, UDD)
# packages = ["src:linux"]          # optional: restrict searches to these packages (binary name or "src:"-prefixed)
udd = true                          # optional: search UDD for packages you maintain/upload (when packages is unset; requires user)
# udd_ignore_sponsor = true         # optional: exclude sponsored/NMU uploads from UDD (default true)
# ignore_pending = false            # optional: hide "pending-fixed" bugs from open searches
```

bugrep never searches an entire GitHub/GitLab/Gitea/Forgejo instance or all
of Launchpad — those backends require an explicit scope, as shown above.
Bugzilla, Jira and Redmine have no such requirement, since they're normally
one self-contained instance already.

### Debian BTS (Debbugs)

The `debbugs`/`bts` backend talks to a Debbugs instance's SOAP API
(`cgi-bin/soap.cgi`), e.g. bugs.debian.org or debbugs.gnu.org. It's
read-only and anonymous; `user` is your email address, used to resolve
`--assignee me`/`--reporter me`, as the default owner/maintainer scope when
no package or reporter filter is given, and as the `email1` parameter for
UDD queries.

`-p` takes a binary package name or a `src:`-prefixed source package and
covers both binary and source packages. When `packages` is set in config,
searches (including `-l` and `--raw`) stay within that package scope (a bare
`-p linux` under `packages = ["src:linux"]` narrows to `src:linux` rather
than widening to binary `linux`); when `packages` is unset and `udd = true`,
open searches union `owner`/`maint` SOAP queries with UDD's view of every
package you maintain or upload (sponsored/NMU uploads are excluded unless
`udd_ignore_sponsor = false`). `--raw` accepts a `get_bugs` query string
such as `--raw "package=apt&severity=serious&archive=both"` (`-p` can supply
the package scope when `--raw` omits `package`/`src`/`affects`, and combining
`-p` with a raw scope key is rejected since Debbugs ORs repeated keys).

An unfiltered search (no `-p`, `-a`, `-r`, `-l`, configured `packages`,
`user` or `udd`) can't be sent to Debbugs as-is — `get_bugs` requires at
least one selective key — so bugrep always warns and inspects only the
newest 500 bugs (defaulting to those updated in the last 30 days unless
`--since`/`--created-since` is given); pass a selective filter to search
older bugs. Discovery sub-queries and `get_status` batches (200 bugs each)
run up to `concurrency` requests in parallel, newest bugs first, so a
`--timeout` keeps the newest results. As with GitLab, Gitea/Forgejo and
Launchpad fan-out searches, if one discovery sub-query fails for a
non-timeout reason while others succeed, bugrep logs a warning to `stderr`
and returns the surviving results (exiting 0; only `--timeout` triggers
exit status 2, or exit 1 when every discovery query fails).

Example searches against bugs.debian.org (tracker named `debian`):

```sh
# Recently active bugs in the kernel source package. Raise --timeout: the
# default 20s is too short to hydrate src:linux's thousands of open bugs,
# and you'll get the newest ones plus an "incomplete" warning (exit 2).
bugrep search -t debian -p src:linux --since 12w --timeout 120s

# Pinpoint one bug by its subject text (all words must match; subject,
# summary, package and source are searched case-insensitively).
bugrep search -t debian -p linux "CONFIG_SND_USB_AUDIO_MIDI_V2"

# Combine package, tags and text; tags are ANDed (bug must have them all).
bugrep search -t debian -p src:linux -l patch --timeout 120s

# Follow a reassigned bug: #1040254 was filed against
# xserver-xorg-video-nouveau but is now owned by libgl1-mesa-dri, so search
# the package it's currently assigned to.
bugrep search -t debian -p libgl1-mesa-dri "Caught signal 11"

# Find ITPs and other reports from one submitter.
bugrep search -t debian -r someone@debian.org
bugrep search -t debian -p wnpp "golang-github-distribution"

# Closed bugs: -s closed also scans the archive index, which holds a much
# larger set of bugs to hydrate on big packages. Keep it to smaller packages
# or raise --timeout and use --since/--created-since to post-filter.
bugrep search -t debian -p xserver-xorg-video-nouveau -s closed --timeout 120s

# Native get_bugs passthrough (keys are ANDed, repeated values ORed).
bugrep search -t debian --raw "package=wnpp&severity=wishlist&submitter=rafael@rcpassos.me"

# One bug with its full log: the first message becomes the body, later
# messages become comments.
bugrep show debian#1093775 --comments
```

### Concurrent paging

When a tracker reports how many issues match, bugrep reads the first page of
results and then fetches the rest in parallel, `concurrency` pages at a time
(default 4, at most 16; `concurrency = 1` reads one page at a time). This
applies to Bugzilla (Red Hat's fork, the only one that reports a total),
Gitea/Forgejo, GitLab, Redmine and Jira Server/Data Center; Debbugs uses
`concurrency` to hydrate `get_status` batches in parallel. Jira Cloud,
GitHub and Launchpad, and Bugzilla instances that don't report a total, read
one page at a time.

`--timeout` limits the whole search on each tracker, not each request. When
it runs out after some results were read, bugrep prints those results, warns
how many of the matches it got (e.g. `rhbz: incomplete: timed out after 500
of 915 results`), and exits with status 2. With the default `--sort updated`
the results kept are the most recently updated ones. Red Hat's Bugzilla
returns only 20 bugs per page, so a broad search there may need a higher
`concurrency`, a longer `--timeout`, or a narrower query.

### Credentials

For each `*_env`/`*_cmd`/`*_keyring` pair, bugrep tries them in that order,
then falls back to a literal value (e.g. `token = "..."`, discouraged —
bugrep warns if the config file is readable by anyone but you):

| Field | Meaning |
|---|---|
| `token_env` / `api_key_env` | read from this environment variable |
| `token_cmd` / `api_key_cmd` | run this command (e.g. `["pass", "show", "jira/token"]`) and use its stdout, trimmed |
| `token_keyring` / `api_key_keyring` | read from the OS keyring; `"bugrep/redmine"` means service `bugrep`, account `redmine` |
| `token` / `api_key` | a literal value in the file |

GitHub, GitLab, Gitea/Forgejo, Bugzilla and Redmine all work anonymously
against public data if no credential is configured (at a lower rate limit).
Launchpad and Debbugs have no supported authentication in this version —
they're always anonymous. Jira always requires credentials.

## Commands

| Command | Does |
|---|---|
| `bugrep search [text...]` | federated search; see `--help` for all filters (`-t`, `-s`, `-a`/`-r`, `-l`, `-p`, `--since`, `--sort`, `--raw`, ...) |
| `bugrep show <ref>` | one issue's details; `--comments` also fetches comments |
| `bugrep open <ref>` | open an issue in `$BROWSER` |
| `bugrep trackers list` | list configured instances |
| `bugrep trackers test [name...]` | check connectivity and authentication |
| `bugrep config init` | write a default config for the open Linux distro trackers |
| `bugrep completion <shell>` | generate a shell completion script (bash/zsh/fish/powershell) |

An issue reference (`<ref>` above) is `<tracker>#<key>`, e.g. `rhbz#2234567`,
`jira-work#PROJ-123`, or `gh#owner/repo#42` — the tracker name is whatever
you called its `[trackers.<name>]` section, so naming a Bugzilla instance
`boo` (for bugzilla.opensuse.org) gives refs like `boo#1282853`.

Output defaults to a table; `-o json`, `-o jsonl`, `-o csv` and `-o md` are
also available, and `--columns` picks which fields to show.

## Develop

```sh
make check       # fmt-check + vet + golangci-lint + race tests — what CI runs
make test        # go test ./...
make test-race   # go test -race ./...
make lint        # golangci-lint run ./...
make fmt         # gofmt -w .
make cover       # coverage report
```

See `GNUmakefile` for the full target list.

### Adding a new bug tracker

Each tracker type is one package under `internal/backend/<name>/` that
implements the `core.Backend` interface (see `internal/core/types.go`):

```go
type Backend interface {
	Name() string
	Type() string
	Search(ctx context.Context, q Query) ([]Issue, error)
	Get(ctx context.Context, key string, withComments bool) (*Issue, error)
	Check(ctx context.Context) error
	Capabilities() Caps
}
```

The existing backends all follow the same layout — `internal/backend/github`
is a good one to copy:

- `<name>.go` — the `Backend` struct, a `New` constructor taking the
  instance's `config.TrackerConfig` plus `httpx.Options`, and the conversion
  of native API responses into `core.Issue`.
- `client.go` — a thin wrapper around `httpx.NewClient(httpOpts)` (which
  gives you timeouts, retries on 429/5xx and `--debug` logging with
  credentials redacted) that sets auth headers and turns non-2xx responses
  into readable errors.
- `translate.go` — turns a `core.Query` into the tracker's native search
  parameters. Enforce any configured scope even when `q.Raw` is set, and
  resolve `Assignee == "me"` to the tracker's own syntax.
- `<name>_test.go` / `translate_test.go` — tests run against an
  `httptest.Server`, constructing the `Backend` struct directly rather than
  going through `New`.

Then wire it up:

1. Call `backend.Register("<type>", New)` from the package's `init()` (see
   `internal/backend/registry.go`). If another tracker shares the same API
   shape, register both type names from one `init()` — the `gitea` package
   does this for `"gitea"` and `"forgejo"`.
2. Blank-import the package in `internal/cli/root.go` next to the others.
3. If the tracker needs new config fields (scope, credentials), add them to
   `config.TrackerConfig`, enforce them in `Config.Validate()` (unknown
   types are rejected there), and document them in `config.StarterTemplate`
   and the Configuration section above. Resolve credentials with
   `config.ResolveCredential`.

Conventions to keep:

- Normalize native statuses to `StateOpen`/`StateClosed` and keep the
  tracker's own status string in `Issue.Status`. Fields a tracker doesn't
  support stay zero-valued; anything worth keeping goes into `Issue.Extra`
  (it shows up in JSON output).
- `Issue.Key` is tracker-native (`"PROJ-123"`, `"owner/repo#42"`); the
  `"<tracker>#<key>"` reference users type comes for free via `Issue.Ref()`.
- Never search a whole multi-tenant instance: require a scope in
  `Validate()` and re-apply it in every query.
- When the per-tracker timeout expires mid-paging, return the results read
  so far via `core.Partial` (or `core.Tally` when a search fans out over
  several targets). If the API reports a total match count, use `paging.All`
  so remaining pages are fetched concurrently.
- Be honest in `Capabilities()` about which `Query` filters the tracker
  applies natively.

Finish with `make check`.
