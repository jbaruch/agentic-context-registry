package release

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v4"
)

func TestHostileReleaseArchiveIsByteIdentical(t *testing.T) {
	t.Parallel()

	first := fixtureBundle(t, false)
	second := fixtureBundle(t, true)
	if len(first.Archives) != 5 {
		t.Fatalf("archives = %d, want 5", len(first.Archives))
	}
	for index, asset := range first.Archives {
		if asset.Name != second.Archives[index].Name || !bytes.Equal(asset.Bytes, second.Archives[index].Bytes) {
			t.Fatalf("archive %q changed across two packs", asset.Name)
		}
		if asset.Name == "acr-windows-amd64.zip" {
			continue
		}
		if !bytes.Equal(gzipPayload(t, asset.Bytes), gzipPayload(t, second.Archives[index].Bytes)) {
			t.Fatalf("tar stream for %q changed across two packs", asset.Name)
		}
		assertHostileArchiveShape(t, asset.Bytes)
	}
	if !bytes.Equal(first.Checksums.Bytes, second.Checksums.Bytes) {
		t.Fatal("checksums.txt changed across two packs")
	}
}

func TestHostileChecksumsManifestShapeAndEncoding(t *testing.T) {
	t.Parallel()

	bundle := fixtureBundle(t, true)
	manifest := bundle.Checksums.Bytes
	if bytes.Contains(manifest, []byte("sha256:")) {
		t.Fatal("checksums.txt used package contentHash encoding")
	}
	if !bytes.Equal(manifest, Checksums(bundle.Archives)) {
		t.Fatal("checksums.txt is not the canonical sorted digest of the packed archives")
	}
	lines := strings.Split(strings.TrimSuffix(string(manifest), "\n"), "\n")
	if len(lines) != 5 {
		t.Fatalf("checksums lines = %d, want 5", len(lines))
	}
	previous := ""
	seen := map[string]string{}
	for index, line := range lines {
		if len(line) < 67 || line[64:66] != "  " || strings.Contains(line, "\t") {
			t.Fatalf("checksum line %d = %q, want lowercase hex, two spaces, POSIX filename", index, line)
		}
		digest, name := line[:64], line[66:]
		if decoded, err := hex.DecodeString(digest); err != nil || len(decoded) != sha256.Size || digest != strings.ToLower(digest) {
			t.Fatalf("checksum digest %q is not 64 lowercase hex characters", digest)
		}
		if name != bundle.Archives[index].Name || strings.Contains(name, "\\") || strings.Contains(name, "/") {
			t.Fatalf("checksum filename %q is not the POSIX archive name %q", name, bundle.Archives[index].Name)
		}
		if previous != "" && name <= previous {
			t.Fatalf("checksums.txt is not lexicographically sorted: %q after %q", name, previous)
		}
		sum := sha256.Sum256(bundle.Archives[index].Bytes)
		if digest != hex.EncodeToString(sum[:]) {
			t.Fatalf("checksum for %q does not match archive bytes", name)
		}
		seen[name] = digest
		previous = name
	}
	if len(seen) != 5 {
		t.Fatalf("checksum filenames = %#v", seen)
	}

	digests, err := ParseArchiveDigests(manifest)
	if err != nil || len(digests) != 5 {
		t.Fatalf("ParseArchiveDigests() = %#v, %v", digests, err)
	}
	uppercase := bytes.ToUpper(manifest[:64])
	uppercase = append(uppercase, manifest[64:]...)
	if _, err := ParseArchiveDigests(uppercase); err == nil {
		t.Fatal("ParseArchiveDigests() accepted uppercase hex")
	}
	singleSpace := bytes.Replace(manifest, []byte("  "), []byte(" "), 1)
	if _, err := ParseArchiveDigests(singleSpace); err == nil {
		t.Fatal("ParseArchiveDigests() accepted a single-space sha256sum line")
	}

	asset := bundle.Archives[0]
	if _, err := VerifyArchiveChecksum(asset.Name, asset.Bytes, manifest); err != nil {
		t.Fatal(err)
	}
	tampered := append([]byte(nil), asset.Bytes...)
	tampered[len(tampered)/2] ^= 0xff
	if _, err := VerifyArchiveChecksum(asset.Name, tampered, manifest); err == nil || !strings.Contains(err.Error(), "discard") {
		t.Fatalf("tampered archive error = %v", err)
	}
	rewritten := bytes.Replace(manifest, []byte(asset.Name), []byte("acr-missing.tar.gz"), 1)
	if _, err := VerifyArchiveChecksum(asset.Name, asset.Bytes, rewritten); err == nil || !strings.Contains(err.Error(), "absent") {
		t.Fatalf("sidecar mismatch error = %v", err)
	}
}

func TestReleaseStampMatchesTagInWorkflow(t *testing.T) {
	t.Parallel()

	source := string(releaseWorkflow(t))
	for _, required := range []string{
		`if [[ "v${reported_version}" != "${TAG}" || "${reported_commit}" != "${COMMIT}" ]]; then`,
		"-X main.version=${VERSION} -X main.commit=${COMMIT}",
	} {
		if !strings.Contains(source, required) {
			t.Errorf("workflow omits tag/commit agreement %q", required)
		}
	}
}

func TestHostileFormulaPinsPublishedChecksums(t *testing.T) {
	t.Parallel()

	bundle := fixtureBundle(t, true)
	digests, err := ParseArchiveDigests(bundle.Checksums.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	formula, err := RenderFormula("1.2.3", digests)
	if err != nil {
		t.Fatal(err)
	}
	source := string(formula)
	for _, digest := range digests {
		if digest.Target.GOOS == "windows" {
			if strings.Contains(source, digest.SHA256) {
				t.Error("formula uses the Windows archive digest")
			}
			continue
		}
		url := "https://github.com/jbaruch/agentic-context-registry/releases/download/v1.2.3/" + digest.Target.Name()
		if !strings.Contains(source, `url "`+url+`"`+"\n      "+`sha256 "`+digest.SHA256+`"`) {
			t.Errorf("formula does not pair URL %s with checksum %s", url, digest.SHA256)
		}
	}
	for _, required := range []string{`bin.install "acr"`, `assert_match version.to_s, shell_output("#{bin}/acr version")`} {
		if !strings.Contains(source, required) {
			t.Errorf("formula omits %q", required)
		}
	}
	for _, forbidden := range []string{"windows", "x86_64", "aarch64", "bottle do", "v1.2.3-rc", "releases/latest/download", "aaaaaaaaaaaaaaaa"} {
		if strings.Contains(source, forbidden) {
			t.Errorf("formula contains %q", forbidden)
		}
	}
	if _, err := RenderFormula("1.2.3-rc.1", digests); err == nil {
		t.Fatal("RenderFormula() accepted a prerelease")
	}
}

func TestHostileWorkflowNeverPrintsSecrets(t *testing.T) {
	t.Parallel()

	contents := releaseWorkflow(t)
	var workflow map[string]any
	if err := yaml.Unmarshal(contents, &workflow); err != nil {
		t.Fatalf("parse release workflow: %v", err)
	}
	jobs, _ := workflow["jobs"].(map[string]any)
	secretPattern := regexp.MustCompile(`(?i)(GH_TOKEN|GITHUB_TOKEN|HOMEBREW_TAP_DEPLOY_KEY|COSIGN_|APPLE_|NOTARY_|\$\{\{\s*secrets\.)`)
	for jobName, jobValue := range jobs {
		job, _ := jobValue.(map[string]any)
		steps, _ := job["steps"].([]any)
		for index, stepValue := range steps {
			step, _ := stepValue.(map[string]any)
			script, _ := step["run"].(string)
			if script == "" {
				continue
			}
			if strings.Contains(script, "set -x") || strings.Contains(script, "printenv") {
				t.Errorf("%s step %d prints the process environment", jobName, index)
			}
			for _, line := range strings.Split(script, "\n") {
				trimmed := strings.TrimSpace(line)
				if strings.HasPrefix(trimmed, "#") {
					continue
				}
				if (strings.Contains(trimmed, "echo") || strings.Contains(trimmed, "printf")) && secretPattern.MatchString(trimmed) {
					t.Errorf("%s step %d logs a secret: %s", jobName, index, trimmed)
				}
				if strings.Contains(trimmed, "${{ secrets.") {
					t.Errorf("%s step %d interpolates a secret into a log line: %s", jobName, index, trimmed)
				}
			}
		}
	}
	source := string(contents)
	if strings.Contains(source, "echo ${{ secrets.") || strings.Contains(source, "printenv") || strings.Contains(source, "set -x") {
		t.Fatal("workflow prints secret material")
	}
}

func assertHostileArchiveShape(t *testing.T, archive []byte) {
	t.Helper()
	reader, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if reader.Name != "" || reader.Comment != "" || !reader.ModTime.IsZero() {
		t.Fatalf("gzip header is not normalized: %#v", reader.Header)
	}
	tarReader := tar.NewReader(reader)
	want := []struct {
		name string
		mode int64
	}{{name: "LICENSE", mode: 0o644}, {name: "acr", mode: 0o755}}
	for index, expected := range want {
		header, err := tarReader.Next()
		if err != nil {
			t.Fatalf("entry %d: %v", index, err)
		}
		if header.Name != expected.name || header.Mode != expected.mode || header.Typeflag != tar.TypeReg {
			t.Fatalf("entry %d = %#v", index, header)
		}
		if !header.ModTime.Equal(time.Unix(0, 0).UTC()) || !header.AccessTime.IsZero() || !header.ChangeTime.IsZero() {
			t.Fatalf("entry %q timestamps = mtime %v atime %v ctime %v", header.Name, header.ModTime, header.AccessTime, header.ChangeTime)
		}
		if header.Uid != 0 || header.Gid != 0 || header.Uname != "" || header.Gname != "" {
			t.Fatalf("entry %q owners = uid %d gid %d uname %q gname %q", header.Name, header.Uid, header.Gid, header.Uname, header.Gname)
		}
	}
	if _, err := tarReader.Next(); err != io.EOF {
		t.Fatalf("unexpected trailing entry: %v", err)
	}
}

func gzipPayload(t *testing.T, archive []byte) []byte {
	t.Helper()
	reader, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	payload, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func runVersionJSON(t *testing.T, binary string) struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
} {
	t.Helper()
	command := exec.Command(binary, "version", "--json")
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		t.Fatalf("run %s version --json: %v, stderr = %q", binary, err, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("%s version --json stderr = %q", binary, stderr.String())
	}
	var envelope struct {
		OK      bool   `json:"ok"`
		Command string `json:"command"`
		Result  struct {
			Version string `json:"version"`
			Commit  string `json:"commit"`
		} `json:"result"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
		t.Fatalf("decode %s version JSON %q: %v", binary, stdout.String(), err)
	}
	if !envelope.OK || envelope.Command != "version" {
		t.Fatalf("%s version envelope = %#v", binary, envelope)
	}
	return envelope.Result
}
