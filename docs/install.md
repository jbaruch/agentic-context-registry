# Installing acr

ACR supports project operations on macOS and Linux on amd64 or arm64. WSL uses the Linux build for its architecture, not the Windows ZIP. On native Windows AMD64, `acr install`, `acr check`, `acr realize`, and `acr uninstall` are experimental, outside the 1.0 contract, and limited to the [Codex project subset on local NTFS](realization.md#native-windows-project-subset). For hooks, see the [PowerShell requirements](adapters.md#native-adapters). The release workflow builds a portable native Windows AMD64 ZIP and checks it with `acr.exe version --json`.

## Homebrew

Homebrew is the recommended installation path on macOS and Linux. Use `brew upgrade` to move a Homebrew installation to a newer release.

```shell
brew install jbaruch/agentic-context-registry/acr
```

Confirm the installed version:

```console
$ acr version
# fixture: bare
# exit: 0
Version <version>
```

The release workflow installs and tests the generated formula on macOS and Linux before it updates the `jbaruch/agentic-context-registry` tap in `jbaruch/homebrew-agentic-context-registry`.

When a newer release exists, an `acr` command run on a terminal prints one line on stderr before its own output, naming the new version and `brew upgrade jbaruch/agentic-context-registry/acr`. [Release notice](cli.md#release-notice) describes when the line appears and how `ACR_VERSION_CHECK=off` silences it.

## Windows installation

These options are experimental on native Windows x64 (AMD64). Please try them and [file issues](https://github.com/jbaruch/agentic-context-registry/issues/new). In WSL, use the Linux build for your architecture.

If you already have Scoop installed, run these commands in PowerShell to add the [ACR bucket](https://github.com/jbaruch/scoop-acr) and install `acr`:

```powershell
scoop bucket add acr https://github.com/jbaruch/scoop-acr
scoop install acr/acr
```

Confirm the installed version:

```console
$ acr version --json
# fixture: bare
# exit: 0
{"ok":true,"command":"version","result":{"version":"<version>"}}
```

Scoop is a temporary package-manager option until installation from the default WinGet catalog is verified. To install without Scoop, follow the [verified portable ZIP instructions](#native-windows-amd64).

## Direct download

On macOS and Linux, direct download is supported. The release archive is verifiable and works without Homebrew. Each new release requires downloading and verifying the archive again by hand; Homebrew moves an installed copy forward with `brew upgrade`. The [release notice](cli.md#release-notice) still appears for a directly downloaded binary, pointing at the releases page and this document, but the upgrade itself is manual: download and verify the new archive exactly as below.

Choose the archive for the current machine.

The release workflow prepares five archives and their matching CycloneDX SBOMs, plus `checksums.txt` and `checksums.txt.sigstore.json`.

| Operating system | Architecture | Archive | SBOM |
| --- | --- | --- | --- |
| macOS | Intel | `acr-darwin-amd64.tar.gz` | `acr-darwin-amd64.cdx.json` |
| macOS | Apple silicon | `acr-darwin-arm64.tar.gz` | `acr-darwin-arm64.cdx.json` |
| Linux | amd64 | `acr-linux-amd64.tar.gz` | `acr-linux-amd64.cdx.json` |
| Linux | arm64 | `acr-linux-arm64.tar.gz` | `acr-linux-arm64.cdx.json` |
| Native Windows | amd64 | `acr-windows-amd64.zip` | `acr-windows-amd64.cdx.json` |

On macOS or Linux, download one archive, its matching SBOM, and the verification assets from the latest stable release. Replace the example assets when needed. For the portable Windows ZIP, see [Native Windows AMD64](#native-windows-amd64).

```shell
asset=acr-darwin-arm64.tar.gz
sbom=acr-darwin-arm64.cdx.json
base=https://github.com/jbaruch/agentic-context-registry/releases/latest/download
curl -LO "$base/$asset"
curl -LO "$base/$sbom"
curl -LO "$base/checksums.txt"
curl -LO "$base/checksums.txt.sigstore.json"
```

### Verify the download

Verify the archive digest on macOS:

```shell
shasum -a 256 --ignore-missing -c checksums.txt
```

On Linux:

```shell
sha256sum --ignore-missing -c checksums.txt
```

In PowerShell, run `Get-FileHash -Algorithm SHA256 -LiteralPath $asset` and compare the full hash, ignoring letter case, with the line for that exact archive in `checksums.txt`. Do not continue if the line is missing or the hash differs.

The checksum manifest has one keyless Sigstore signature. Verify it with [cosign](https://docs.sigstore.dev/cosign/verifying/verify-blob/):

```shell
cosign verify-blob \
  --bundle checksums.txt.sigstore.json \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity-regexp '^https://github\.com/jbaruch/agentic-context-registry/\.github/workflows/release-cli\.yml@refs/tags/v' \
  checksums.txt
```

GitHub also stores keyless build provenance for every archive:

```shell
gh attestation verify "$asset" --repo jbaruch/agentic-context-registry
```

In PowerShell, run the same `cosign` command on one line without the trailing backslashes. The `gh` command works as shown with `$asset` set to the ZIP filename.

After all checks pass for a macOS or Linux archive, extract it. It contains `acr` and its Apache-2.0 `LICENSE`.

```shell
tar -xzf "$asset"
```

```console
$ ./acr version --json
# fixture: bare
# exit: 0
{"ok":true,"command":"version","result":{"version":"<version>"}}
```

### Native Windows AMD64

The native Windows ZIP is [experimental](compatibility.md#platform-support).

When a stable release includes the Windows ZIP, download it, its matching SBOM, and the two verification files listed above from that same release. In PowerShell, change to the download directory and set the archive filename.

```powershell
$asset = 'acr-windows-amd64.zip'
```

Follow [Verify the download](#verify-the-download) before extracting. The ZIP contains `acr.exe` and its Apache-2.0 `LICENSE`. Extract it into a new directory and run the version check.

```powershell
Expand-Archive -LiteralPath $asset -DestinationPath .\acr-windows-amd64
.\acr-windows-amd64\acr.exe version --json
```

## macOS signing and Gatekeeper

The supported macOS install paths are Homebrew, the `curl` direct download above, and `go install`. None of these paths sets the `com.apple.quarantine` attribute on the installed binary.

Release binaries are not Apple-notarized. A binary obtained through a browser is quarantined and blocked by Gatekeeper; a browser download is not a supported install path. Go's linker ad-hoc-signs darwin/arm64 binaries, while darwin/amd64 binaries carry no Apple signature.

Checksums, the Sigstore bundle, GitHub provenance, cross-compilation, native execution, and Homebrew installation remain automated CI gates; no shipped module claims a testing carve-out.

## Go developer install

Developers with the Go version declared in `go.mod` can install an exact stable module version. This is a developer convenience that pins the version requested and has no upgrade path.

```shell
go install github.com/jbaruch/agentic-context-registry/cmd/acr@v1.2.3
```

Use `@latest` to request the latest stable module version. A Go proxy build reports the module version. It does not carry a VCS revision, so `acr version` omits the source commit for that installation path.

A binary directly inside the directory `go install` writes to — `GOBIN`, else the first `GOPATH` entry's `bin`, else `$HOME/go/bin` — receives the [release notice](cli.md#release-notice) with `go install github.com/jbaruch/agentic-context-registry/cmd/acr@latest` as its upgrade command.

## Reproducing a release build

Use a clean checkout at the release tag and the Go version from `go.mod`. The clean Git state matters because Go embeds VCS metadata in the executable.

```shell
version=1.2.3
commit="$(git rev-parse HEAD)"
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
  go build -trimpath \
  -ldflags "-s -w -X main.version=$version -X main.commit=$commit" \
  -o acr ./cmd/acr
```

Change `GOOS` and `GOARCH` to a pair in the archive table. Use `-o acr.exe` for Windows. Repeating the command with the same clean tagged source, toolchain, and flags produces identical bytes.
