# homehost

Command-line client for the homehost agent API. Standard library only.

## Install

    curl -fsSL https://homehost.risktozero.sh/install.sh | sh

After that, `homehost update` installs new releases in place, and at a terminal the CLI mentions a new release once a day (`HOMEHOST_NO_UPDATE_CHECK=1` turns that off). Releases come from pushing a `cli-vX.Y.Z` tag; see `docs/agent-access.md`.

## Build

    go -C apps/cli build -o bin/homehost .

Cross-build for darwin/arm64:

    GOOS=darwin GOARCH=arm64 go -C apps/cli build -o bin/homehost-darwin-arm64 .

## Login

Create an access token on the Agent access page, then pipe it in. The token is never a command-line argument, so it stays out of shell history:

    printf '%s\n' "$TOKEN" | homehost login --url https://panel.example

The token is validated with `GET /api/token` (so non-read tokens can log in) and saved to `$XDG_CONFIG_HOME/homehost/cli.json` (or `~/.config/homehost/cli.json`), mode 0600 in a 0700 directory. Login prints the account, scopes and token expiry. `HOMEHOST_URL` and `HOMEHOST_TOKEN` override the saved values. The URL must be https; plain http is accepted only for localhost and private LAN addresses.

## Commands

    homehost logout
    homehost machines
    homehost status <machine>
    homehost exec [--cwd DIR] [--timeout SEC] <machine> -- <command...>
    homehost cat <machine> <path>
    homehost put [--mode 0644] <machine> <local-file|-> <path>
    homehost start <machine>
    homehost stop <machine>
    homehost create --name NAME --plan PLAN [--recipe RECIPE] [--ssh-pubkey KEY] [--desktop-env ENV] [--eula]
    homehost delete <machine>
    homehost retry-setup <machine>
    homehost approve <machine> [--reason TEXT]
    homehost reject <machine> [--reason TEXT]
    homehost retry <machine>
    homehost web <machine> <hostname> <port>
    homehost web --clear <machine>
    homehost services <machine>
    homehost service-create <machine> --name NAME --template ID
    homehost service-action <machine> <service> <deploy|start|stop|restart>
    homehost service-port <machine> <service> <port|none>
    homehost service-logs <machine> <service>
    homehost service-delete <machine> <service>
    homehost mcp-config
    homehost update [--check]
    homehost version

`status` prints the enriched machine record: plan/recipe, setup status/step/error,
SSH gateway address, desktop URL where present, and any box web exposure.
`create` requires an operator-approved account (and, for pending-tier or
operator-gated plans, an operator approval token for `approve`/`reject`/`retry`).
A pinned token cannot create machines. `delete` cancels a box you own and
queues teardown.

`approve`, `reject`, and `retry` require an operator token with
`machines:approve` scope and act on the owner's own machine; member tokens
receive 403 even when the scope is present. `retry-setup` retries a failed
setup step on a running machine.

`web <machine> <hostname> <port>` exposes one HTTP port on the box under the
panel base domain (one lowercase DNS label under `BASE_DOMAIN`, e.g.
`potluk-staging.homehost.risktozero.sh`). The hostname and port must be set
together; `web --clear <machine>` removes the exposure. This is separate from
a managed-service web address and works for owner-managed stacks.

`services` lists managed services on a machine. Service commands currently
create template services (`--template ID`) and operate on the machine-scoped
service routes; service environment values remain panel-session only and are
not accepted by the CLI. `service-port <port|none>` sets or clears a service
web port; `service-action` accepts `deploy`, `start`, `stop`, or `restart`.

`exec` joins the arguments after `--` with spaces and runs the result with `/bin/sh -c` on the machine. The exit code is the remote exit code, `124` on timeout, and `1` on API or transport errors. `cat` and `put` are limited to 4 MiB.

`homehost mcp-config` prints setup commands that reference `$HOMEHOST_TOKEN`; it never prints the token.

## Tests

    go -C apps/cli test ./...
