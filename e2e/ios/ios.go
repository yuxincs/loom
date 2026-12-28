package ios

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	api "github.com/yuxincs/loom/e2e/http"
	"github.com/yuxincs/loom/e2e/internal/check"
	"github.com/yuxincs/loom/e2e/runner"
)

const shared = "testSharedScenarios"

var diagnostics = []string{
	"testForgetLoginAfterFailedRestore",
	"testLedgerAndStarred",
	"testNativeMergeAndExport",
	"testReaderCache",
	"testVerifyConnectionSecurity",
}

func Run(lib *runner.Library, target string, suite *runner.Suite) {
	root := lib.Backend.Root
	lib.Backend.Stop()
	client := api.HTTPS(root)
	defer client.CloseIdleConnections()
	token := api.Create(root, "Loom UI tests").Token
	backend, endpoint := runner.StartWithTLS(root, lib.Runtime.URL)
	lib.Backend = backend
	u := check.Must(url.Parse(endpoint))
	check.That(u.Scheme == "https" && u.Hostname() == "127.0.0.1" &&
		u.Port() != "" && u.Port() != "0" && u.Path == runner.APIPrefix && token != "",
		"expected an authenticated loopback test library")
	req := check.Must(http.NewRequest("GET", endpoint+"/documents", nil))
	req.Header.Set("Authorization", "Bearer "+token)
	runner.Do(client, req, 200)
	runTests(lib, target, suite, u.Scheme+"://"+u.Host, token)
	lib.VerifyCorpus()
}

func runTests(lib *runner.Library, target string, suite *runner.Suite, origin, token string) {
	root := lib.Root
	defer Cleanup(root)
	id := prepare(root, target, lib.Uploads)
	xcode := func(bundle, selection string) *exec.Cmd {
		cmd := exec.Command("xcodebuild", "-quiet", "test", "-project", "ios/Loom.xcodeproj",
			"-scheme", "Loom", "-configuration", "Debug",
			"-derivedDataPath", filepath.Join(root, "DerivedData"),
			"-destination", "platform=iOS Simulator,id="+id,
			"-resultBundlePath", bundle, "-parallel-testing-enabled", "NO",
			"-"+selection+"-testing:LoomUITests/LoomUITests/"+shared)
		env := slices.DeleteFunc(runner.CleanEnv(), func(entry string) bool { return strings.HasPrefix(entry, "TEST_RUNNER_LOOM_") })
		cmd.Env = append(env, "TEST_RUNNER_LOOM_TARGET="+target, "TEST_RUNNER_LOOM_TEST_URL="+origin, "TEST_RUNNER_LOOM_TEST_TOKEN="+token)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		return cmd
	}
	bundle := filepath.Join(root, target+"-shared.xcresult")
	outcome := check.Catch(func() { runner.Drive(xcode(bundle, "only"), target, lib, suite) })
	verify(bundle, []string{shared}, token, outcome)
	if suite.Diagnostics {
		bundle = filepath.Join(root, target+"-diagnostics.xcresult")
		cmd := xcode(bundle, "skip")
		cmd.Env = append(cmd.Env, "TEST_RUNNER_LOOM_TEST_PLAN="+string(check.Must(os.ReadFile(filepath.Join(root, "plan.json")))))
		verify(bundle, diagnostics, token, cmd.Run())
	}
	fmt.Println("Loom UI checks passed on", target)
}

type testNode struct {
	Name, NodeIdentifier, Result string
	Children                     []testNode
}

func passed(nodes []testNode, method string) bool {
	for _, node := range nodes {
		if node.Result == "Passed" {
			for _, id := range []string{node.Name, node.NodeIdentifier} {
				if filepath.Base(strings.TrimSuffix(id, "()")) == method {
					return true
				}
			}
		}
		if passed(node.Children, method) {
			return true
		}
	}
	return false
}

func verify(bundle string, methods []string, token string, outcome error) {
	report := func(kind string) []byte {
		return check.Must(exec.Command("xcrun", "xcresulttool", "get", "test-results", kind, "--path", bundle).Output())
	}
	if outcome != nil {
		_ = check.Catch(func() {
			summary := check.Decode[struct {
				TestFailures []struct{ FailureText string }
			}](report("summary"))
			for _, failure := range summary.TestFailures {
				fmt.Fprintln(os.Stderr, strings.ReplaceAll(failure.FailureText, token, "[redacted]"))
			}
		})
		check.OK(outcome)
	}
	// Xcode can report success after discovering zero tests.
	tree := check.Decode[struct{ TestNodes []testNode }](report("tests"))
	for _, method := range methods {
		check.That(passed(tree.TestNodes, method), "XCTest did not pass %s", method)
	}
}
