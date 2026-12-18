# Bunny 🐰

A toolchain manager for Java and Node developers: a single-binary alternative to SDKMAN. Bunny installs JDKs, Node, Maven, Gradle, and supporting IDEs under a single directory, `~/.bunny`. Packages run directly against your host environment by default (`~/.m2`, `~/.gradle`, `~/.npm`), with an optional per-package sandbox when you want isolated application state or fewer integrations. No sudo or shell hooks.

Bunny currently supports Linux on `x86_64`/`amd64`.

> [!WARNING]
> **Experimental / Pre-1.0**: Bunny is under active development. Command interfaces, configuration schemas, manifest formats, and storage layouts may change between releases. Check the [Changelog](CHANGELOG.md) before upgrading. If you require production-grade stability today, consider [SDKMAN](https://sdkman.io/), [mise](https://mise.jdx.dev/), or [asdf](https://asdf-vm.com/).

**1. Install bunny**

```bash
curl -fsSL https://raw.githubusercontent.com/cristatus/bunny/main/install.sh | sh
```

**2. Wire up your shell**

```bash
~/.bunny/bin/bunny setup && exec $SHELL
```

**3. Install a toolchain and use it**

```bash
bunny install jdk-21 maven
mvn -version
```

## Why Bunny

Most developers assemble Java and Node workstations from a fragmented mix of `sdkman`, `nvm`, `mise`, `asdf`, Homebrew, Flatpak, and manual tarballs. Bunny unifies that under one focused tool:

- **Host-native by default**: `mvn`, Gradle, and npm use their normal cache paths unless you redirect them. Trusted apps can opt into a bubblewrap sandbox — always on, or for a single launch.
- **Single binary, no shell hooks**: `bunny setup` wires PATH and completions into shell startup. Executables dispatch through symlinks via `argv[0]`, so behavior is consistent across terminals, IDEs, and containers.
- **Per-project version pinning**: Drop a `.bunny-version` file in a project root to pin a bare version (`jdk 21`) or a specific vendor package (`jdk corretto-21`). Pins keep selecting the package after updates.
- **First-class Java toolchains**: Multi-vendor JDK support (Temurin, Corretto, Zulu, GraalVM) via the [Foojay Disco API](https://api.foojay.io/disco/v3.0), with automated Gradle/Maven toolchain configuration.
- **Curated catalog**: JDKs, Node, IDEs, and everyday CLI tools. See [bunny-catalog](https://github.com/cristatus/bunny-catalog).
- **Forkable for teams**: Point `catalogs:` at an internal endpoint or a checkout on disk to distribute your own toolchains, or list it alongside the public catalog to add packages without forking.

See the [Portability Model](docs/portability.md) and [Configuration](docs/config.md) for how this works under the hood.

## Quick Start

```bash
# 1. Install bunny binary
curl -fsSL https://raw.githubusercontent.com/cristatus/bunny/main/install.sh | sh

# 2. Configure environment (shell rc, completions, and desktop session env)
~/.bunny/bin/bunny setup
exec $SHELL
bunny doctor

# 3. Install core toolchains and IDEs
bunny install jdk-21 maven gradle
bunny install node-22 pnpm
bunny install idea code

# 4. Verify
mvn -version
java -version
code .
```

To install a specific version of Bunny, pass the version to the installer:

```bash
curl -fsSL https://raw.githubusercontent.com/cristatus/bunny/main/install.sh | BUNNY_VERSION=v0.8.0 sh
```

Bunny itself is a single binary, but package installs need **bubblewrap** and
working unprivileged user namespaces, even when runtime sandboxing is off.
Install it through your distribution first (`sudo apt install bubblewrap` on
Debian/Ubuntu, `sudo pacman -S bubblewrap` on Arch). See
[Sandboxing](docs/sandbox.md) for the extra helpers ephemeral homes, private
networking, and filtered D-Bus require.

To use another root (useful for CI, containers, and fleet images), set `BUNNY_HOME=/opt/bunny`.

### Optional per-package sandboxing

Sandbox activation is explicit and scoped to exact package IDs:

```yaml
sandbox:
  packages:
    code:
      profile: desktop
```

```bash
code .                                        # always sandboxed
bunny run --sandbox-profile agent codex -- .  # sandboxed for this launch only
```

The default `scoped` boundary isolates application state and can disable
network or desktop integrations; `boundary: hardened` adds a deny-by-default,
kernel-enforced filesystem and namespace boundary. See
[Sandboxing](docs/sandbox.md) for profiles, home modes, and the trust model.

## Java Workflow

```bash
# Install multiple JDKs side-by-side
bunny install jdk-21 jdk-17 corretto-21 graalvm-21

# Set the global default JDK
bunny use jdk-21

# Run a one-off command with a specific JDK
bunny run jdk-17 -- -version

# Pin versions per project in ./.bunny-version
bunny pin jdk 17
java -version    # Resolves to JDK 17 within the project directory
mvn -version     # Receives JAVA_HOME for the same pinned JDK

# Install SDKs selected by the project
bunny install --project
```

Bunny automatically maintains **Gradle and Maven toolchains**. A project configured for Java 17 compiles against Bunny's JDK 17 even when Gradle runs under JDK 21. See [First-class Java](docs/java.md).

## Node Workflow

```bash
# Install Node versions and package managers
bunny install node-22 node-24 pnpm bun

# Pin Node per project
bunny pin node 22
node --version   # 22.x
```

`npm -g` installs packages into the active Node version's prefix, so global packages stay scoped to their Node release (similar to `nvm`). Package caches (`~/.npm`, `~/.local/share/pnpm`) remain shared across versions.

## Command Reference

| Command | Description |
| :--- | :--- |
| `bunny install <id...>` | Install one or more packages (`-f/--force` to reinstall) |
| `bunny uninstall <id...>` | Remove packages (`--purge` to also delete associated data, `-y/--yes` to skip its prompt) |
| `bunny list` | List installed packages (`-t/--tag`, `--capability`, `--kind`, `--active`) |
| `bunny search [query...]` | Search the catalog, ranked by match strength (`-t/--tag`, `--capability`, `--kind`, `--installed`, `--available`) |
| `bunny info <id>` | Display package details, active provider state, pins, and dependents |
| `bunny use <id>` | Switch the active global provider for a capability (e.g. `jdk-21`) |
| `bunny pin <capability> <version>` | Pin a capability to a package in `./.bunny-version` |
| `bunny pin --init` | Create SDK pins from inherited pins and active providers |
| `bunny install --project` | Install missing SDKs selected by project pins |
| `bunny unpin <capability>` | Remove a capability pin from `./.bunny-version` |
| `bunny run <id> [-- args]` | Execute a package binary (`--sandbox`, `--no-sandbox`, `--sandbox-profile <name>`, `--explain`, `-c/--command`) |
| `bunny update [id]` | Check for package updates (`--apply` to install them; defaults to every installed package) |
| `bunny self-update` | Check GitHub for a newer bunny release and install it |
| `bunny doctor` | Validate layout, configuration, catalog health, shims, links, and pins |
| `bunny setup` | Configure user session environment, completions, and shell rc integration (`--shell`, `--desktop`) |
| `bunny init [shell]` | Output shell initialization snippet (`bash`, `zsh`, `fish`, `sh` for `~/.profile`) |
| `bunny completion [shell]` | Output shell tab-completion script (`bash`, `zsh`, `fish`) |
| `bunny clean [id]` | Prune the download cache, abandoned installs, and versions no link points at (`--all` to drop the cache of installed packages too) |
| `bunny reshim [target]` | Regenerate shims for globally installed executables (`npm -g`, etc.); defaults to every provider |
| `bunny toolchains` | Regenerate Gradle/Maven JDK toolchain configuration from installed JDKs |

Every command also accepts the global `-l/--log-level` and `--no-progress` flags.

## Documentation

- [First-class Java](docs/java.md): Multi-vendor JDK support, toolchains, and runtime `requires` constraints.
- [Portability Model](docs/portability.md): Default host-native execution, data redirection, and optional runtime isolation.
- [Sandboxing](docs/sandbox.md): Per-package bwrap execution with isolated, ephemeral, or clean home state, built-in/custom profiles, path masks, network modes, and the hardened boundary.
- [Configuration](docs/config.md): `config.yaml` reference, data redirection, and sandbox activation.
- [Per-project Pinning](docs/pinning.md): `.bunny-version`, project provisioning, and IDE setup.
- [Team Deployment](docs/teams.md): Forking catalogs, private hosting, and reproducible environments.
- [Corporate Environments](docs/corporate.md): Proxies, custom CA roots, Maven settings, and air-gapped workflows.
- [Architecture](docs/architecture.md): Package boundaries, state management, and transactional mutations.
- [Changelog](CHANGELOG.md): Release history and migration notes.
- [Roadmap](ROADMAP.md): Project scope and non-goals.

## Directory Layout

Everything bunny installs lives under one root, `~/.bunny`:

```
~/.bunny/
├── bin/                    Bunny binary and symlink shims (argv[0] dispatch)
├── sdk/{id}                SDKs and toolchains (JDKs, Node, Maven, Gradle)
├── cli/{id}                Standalone CLI tools (ripgrep, jq, gh)
├── app/{id}                GUI applications (code, zed, idea)
├── store/{id}/{version}/   One tree per installed version; {kind}/{id} links to one
├── staging/                Installs in progress
├── current/{capability}    The active provider, e.g. current/jdk → sdk/jdk-21
├── data/{id}/              Per-package data directories ({data} placeholder)
├── share/                  Desktop entries, icons, man pages, completions
├── cache/                  Downloads and catalog index
├── state/                  state.json, manifest snapshots, install journal, mutation lock
└── config/config.yaml      User configuration
```

An update unpacks the new version beside the old ones and switches the link, so
a running IDE or Gradle daemon keeps the tree it started from. Old versions stay
until `bunny clean` removes them; `bunny doctor` counts them.
A path a tool resolved through the link, such as a JVM's `java.home`, keeps
working until then.

Outside the root, `bunny setup` adds one line to your shell rc and, in a
graphical session or with `--desktop`, writes
`~/.config/environment.d/bunny.conf` (or, without a systemd user session, a
line in `~/.profile`), which puts `~/.bunny/share` on `XDG_DATA_DIRS` so the
desktop finds bunny's applications. Log out and back in once after the first
setup; later installs appear without it. `bunny doctor` reports when the
desktop session does not yet find them and whether to run `bunny setup` or log
in again.

Set `$BUNNY_HOME` to an absolute path to use another root.

Point an IDE or script at `~/.bunny/sdk/jdk-21` to keep that JDK across
updates, or at `~/.bunny/current/jdk` to follow `bunny use`. For a shorter
path, have bunny keep one for you with [`links:`](docs/config.md#links):

```yaml
links:
  jdk-21: ~/opt/jdk-21
```

Bunny creates the link on install, follows updates, and removes it on
uninstall. Paths must be outside bunny's root, and `bunny doctor` reports
missing, stale, or occupied links. Bunny identifies its links by their target
(the package's install directory); a link pointing anywhere else is left alone.
A link you make yourself that points at a package's install directory is
treated as bunny's and updated or removed with the package.

## Building from Source

```bash
make build      # Output: ./bin/bunny
make test       # Run test suite
make install    # Install binary to ~/.bunny/bin/bunny (or $BUNNY_HOME/bin)
```

## Comparison

Bunny focuses on a curated Linux Java/Node workstation: toolchains, editors, internal catalogs, and optional per-package application isolation. Choose it when those integrations reduce your setup work.

| Alternative | What it already provides | Where Bunny differs |
| :--- | :--- | :--- |
| [SDKMAN](https://sdkman.io/usage/) | JVM SDK versions, vendor selection, `.sdkmanrc`, project SDK installation | Adds Node, editors, and per-package sandbox policies; uses executable shims instead of shell functions |
| [mise](https://mise.jdx.dev/) | Polyglot tools, project-aware shims, lockfiles, environment and task management | Concentrates on Java workstation configuration and persistent package-specific application state |
| [Volta](https://docs.volta.sh/guide/understanding) | Automatic Node/package-manager selection and exact project versions in `package.json` | Covers Java and editors as well as Node; Node-only projects may need no more than Volta |

A few finer points, if you're evaluating closely:

- Bunny's shims still cost a resolver hop on every invocation — no shell hooks doesn't mean zero dispatch cost. [mise supports shims too](https://mise.jdx.dev/dev-tools/shims.html).
- [mise also sandboxes commands](https://mise.jdx.dev/sandboxing.html) via `mise exec`/`mise run`. Bunny's sandbox is policy attached to installed package IDs (including normal shim launches), with isolated/ephemeral home state and namespace boundaries — a different model, not a claim that mise lacks the feature.
- Bunny's project pins select package IDs; they're not artifact lockfiles like [mise.lock](https://mise.jdx.dev/dev-tools/mise-lock.html) — no recorded checksums, no historical-release fetching, no side-by-side patch versions. For repeatable provisioning, pin your catalog to a Git commit instead; see [Team deployment](docs/teams.md#lockfiles-and-reproducibility).

## License

[MIT](LICENSE)
