// Package ios runs XCUITest only on the temporary iPhone and iPad
// simulators created for this worker. No user device is selected.
package ios

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/yuxincs/loom/e2e/fixtures"
	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

const marker = "simulator.nonce"
const filesApp = "com.apple.DocumentsApp"

func simctl(args ...string) string {
	cmd := exec.Command("xcrun", append([]string{"simctl"}, args...)...)
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if args[0] == "bootstatus" {
			lines := strings.Split(strings.TrimSpace(out.String()), "\n")
			fmt.Fprintln(os.Stderr, strings.Join(lines[max(0, len(lines)-12):], "\n"))
		}
		check.That(false, "simctl %s failed (%v): %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(out.String())
}

func regular(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

func prepare(root, target string, files map[string]string) string {
	model := map[string]string{"iphone": "iPhone-17-Pro", "ipad": "iPad-Air-11-inch-M3"}[target]
	check.That(model != "", "unsupported simulator target")
	_, err := os.Lstat(filepath.Join(root, marker))
	check.That(regular(filepath.Join(root, ".test-only")) && os.IsNotExist(err), "expected a fresh test sandbox")
	fmt.Printf("Testing Loom on %s\n", model)
	// Record the unique name before create so the supervisor can clean up
	// even if this process dies before simctl returns the new device ID.
	nonce := uuid.NewString()
	tmp := filepath.Join(root, "simulator.new")
	check.OK(os.WriteFile(tmp, []byte(nonce), 0600))
	check.OK(os.Rename(tmp, filepath.Join(root, marker)))
	id := simctl("create", "Loom-E2E-"+nonce, "com.apple.CoreSimulator.SimDeviceType."+model)
	check.OK(uuid.Validate(id))
	simctl("bootstatus", id, "-b")
	simctl("keychain", id, "add-root-cert", filepath.Join(root, target, "root.cer"))
	uploads := filepath.Join(root, "uploads")
	scan := filepath.Join(uploads, fixtures.Scan)
	if _, err := os.Lstat(scan); !os.IsNotExist(err) {
		check.That(regular(scan), "invalid test scan")
		simctl("addmedia", id, scan)
	}
	stageFiles(id, uploads, files)
	return id
}

func stageFiles(id, uploads string, files map[string]string) {
	simctl("launch", id, filesApp)
	groups := simctl("get_app_container", id, filesApp, "groups")
	var path string
	for line := range strings.SplitSeq(groups, "\n") {
		if group, ok := strings.CutPrefix(line, "group.com.apple.FileProvider.LocalStorage\t"); ok {
			path = strings.TrimSpace(group)
			break
		}
	}
	check.That(path != "", "missing local Files container")
	container := check.Must(filepath.EvalSymlinks(path))
	storage := filepath.Join(container, "File Provider Storage")
	parent := filepath.Dir(container)
	check.That(strings.HasSuffix(parent, "/"+filepath.Join(id, "data/Containers/Shared/AppGroup")),
		"expected the temporary simulator's Files container")
	// On first launch Files may publish its app group before it creates
	// the storage directory. Let the file provider initialize it.
	runner.Until("temporary simulator Files storage", func() bool {
		info, err := os.Lstat(storage)
		if os.IsNotExist(err) {
			return false
		}
		check.OK(err)
		check.That(info.IsDir(), "expected a Files storage directory")
		return true
	})
	for _, name := range slices.Sorted(maps.Keys(files)) {
		source := filepath.Join(uploads, name)
		check.That(filepath.Base(source) == name && regular(source), "invalid picker fixture")
		data := check.Must(os.ReadFile(source))
		file := check.Must(os.OpenFile(filepath.Join(storage, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600))
		_, err := file.Write(data)
		closeErr := file.Close()
		check.OK(err)
		check.OK(closeErr)
	}
}

func Cleanup(root string) {
	path := filepath.Join(root, marker)
	if _, err := os.Lstat(path); os.IsNotExist(err) {
		return
	}
	check.That(regular(filepath.Join(root, ".test-only")) && regular(path), "expected a test sandbox")
	nonce := check.Must(uuid.Parse(string(check.Must(os.ReadFile(path)))))
	name := "Loom-E2E-" + nonce.String()
	report := check.Decode[struct {
		Devices map[string][]struct{ Name, UDID string }
	}]([]byte(simctl("list", "devices", "--json")))
	check.That(report.Devices != nil, "missing simulator list")
	var id string
	for _, devices := range report.Devices {
		for _, d := range devices {
			if d.Name != name {
				continue
			}
			check.That(id == "", "refusing to remove ambiguous test simulator")
			check.OK(uuid.Validate(d.UDID))
			id = d.UDID
		}
	}
	if id != "" {
		_ = check.Catch(func() { simctl("shutdown", id) })
		simctl("delete", id)
	}
	check.OK(os.Remove(path))
}
