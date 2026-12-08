package agentenv

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"

	"github.com/yyZe0122/starscode/v2/internal/providerconfig"
)

const (
	kimiCodeVersion = "2.9.1"
	// The guide is for running the verified program as `acp --login` from a
	// neutral directory with the same isolated instance environment.
	kimiCodeLoginGuide = "kimi-code-acp-login"
)

type ACPCapabilityLimits struct {
	NativeResume        bool
	StrictPlan          bool
	NeedsApprovalBridge bool
	SupportsHandoff     bool
	HostTasks           bool
	SystemPromptAppend  bool
}

type ACPProfile struct {
	Name         string
	Version      string
	Capabilities ACPCapabilityLimits
	LoginGuide   string
}

// DescribeACPProfile returns the pinned product's static limits by value.
func DescribeACPProfile(name string) (ACPProfile, bool) {
	if name != providerconfig.KimiCodeACPProfile {
		return ACPProfile{}, false
	}
	return ACPProfile{
		Name: name, Version: kimiCodeVersion, LoginGuide: kimiCodeLoginGuide,
		Capabilities: ACPCapabilityLimits{NativeResume: true, NeedsApprovalBridge: true},
	}, true
}

type ACPAuthDiagnostic struct {
	Code       string `json:"code"`
	InstanceID string `json:"instance_id"`
	Profile    string `json:"acp_profile"`
	Version    string `json:"version"`
	Guide      string `json:"guide"`
}

func (d ACPAuthDiagnostic) Error() string {
	return fmt.Sprintf("ACP instance %q (%s %s), login guide %s", d.InstanceID, d.Profile, d.Version, d.Guide)
}

// ACPLoginDiagnostic uses only the validated declaration and static guide.
func ACPLoginDiagnostic(instance providerconfig.OfficialInstance) (ACPAuthDiagnostic, bool) {
	profile, ok := DescribeACPProfile(instance.ACPProfile())
	if !ok {
		return ACPAuthDiagnostic{}, false
	}
	return ACPAuthDiagnostic{
		Code: "auth_required", InstanceID: instance.ID(), Profile: profile.Name,
		Version: profile.Version, Guide: profile.LoginGuide,
	}, true
}

// Package tests can supply the digest of an offline native fixture.
var expectedKimiCodeSHA256 = officialKimiCodeSHA256

// Raw executable checksums from platforms[target].checksum in the official
// https://github.com/MoonshotAI/kimi-code/releases/download/%40moonshot-ai%2Fkimi-code%402.9.1/manifest.json
func officialKimiCodeSHA256(goos, goarch string) string {
	switch goos + "/" + goarch {
	case "windows/amd64": // win32-x64
		return "fb104191ede939588b1e8de65dadeed5afe483f05d0fc51a3806a01d441abbce"
	case "windows/arm64":
		return "a4f5107d48464dd80e5e2189750d002ed8fc99fc3eefb036742e56009d18f92e"
	case "linux/amd64": // linux-x64
		return "238682d3febac908feba6777c2fc393fdbba7d7df173c532d2acc8e4d6d87aee"
	case "linux/arm64":
		return "844819ccea479e5dfa4e96be4cba77c958fc94b109fa6bd40cd8838376567236"
	case "darwin/amd64": // darwin-x64
		return "c932374cb6ad4efeff5126806d13826e3fd6beaf96c8a7f74aa493306a369948"
	case "darwin/arm64":
		return "697a310dc8780212a58dc11450ae9668f2b914767c1480d6473bad114671780c"
	default:
		return ""
	}
}

func checkKimiCodeExecutable(path string) error {
	want := expectedKimiCodeSHA256(runtime.GOOS, runtime.GOARCH)
	if want == "" {
		return errors.New("kimi-code has no verified executable for this platform")
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	digest := sha256.New()
	if _, err := io.Copy(digest, file); err != nil {
		return err
	}
	if hex.EncodeToString(digest.Sum(nil)) != want {
		return fmt.Errorf("SHA-256 does not match the official kimi-code %s executable", kimiCodeVersion)
	}
	return nil
}
