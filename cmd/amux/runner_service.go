package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/zainfathoni/amux/internal/config"
	"github.com/zainfathoni/amux/internal/result"
)

const runnerServiceLabelPrefix = "com.zainfathoni.amux.runner."

// Keep account state in the service environment so a deferred install cannot
// change the account of a running process. Never resolve amp through this PATH.
const runnerBin = "amux-runner-bin"
const runnerAmp = `#!/bin/sh
case "$1" in
  --runner-account-email|--runner-account-email=*) exec "${AMUX_RUNNER_AMP:?}" "$@" ;;
esac
exec "${AMUX_RUNNER_AMP:?}" --runner-account-email "${AMUX_RUNNER_ACCOUNT_EMAIL:?}" "$@"
`

var runnerServiceGOOS = runtime.GOOS
var runnerServiceHome = os.UserHomeDir
var runnerServiceUserConfigDir = os.UserConfigDir
var runnerServiceLookPath = exec.LookPath
var runnerServiceTimeout = 30 * time.Second
var runnerServiceExec = func(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

type runnerServiceMetadata struct {
	SchemaVersion     int               `json:"schema_version"`
	Platform          string            `json:"platform"`
	AmpPath           string            `json:"amp_path"`
	Path              string            `json:"path,omitempty"`
	Profiles          []string          `json:"profiles"`
	Artifacts         map[string]string `json:"artifacts"`
	ActivationPending bool              `json:"activation_pending,omitempty"`
	PendingArtifacts  []string          `json:"pending_artifacts,omitempty"`
	PreviousArtifacts map[string]string `json:"previous_artifacts,omitempty"`
}

func (a app) executeRunnerService(in invocation, dir config.Directory) (*result.Envelope, error) {
	env := result.NewEnvelope(strings.Join(in.Path, " "), in.Options.DryRun)
	if len(in.Args) != 0 || !selectorsEmpty(in.Selectors) {
		return &env, result.Request(fmt.Errorf("usage: %s", in.Command.Usage))
	}
	if runnerServiceGOOS != "linux" && runnerServiceGOOS != "darwin" {
		return &env, result.Preflight(fmt.Errorf("runner services are unsupported on %s", runnerServiceGOOS))
	}
	switch in.Command.Name {
	case "install":
		return a.installRunnerServices(in, dir, &env)
	case "remove":
		return a.removeRunnerServices(in, dir, &env)
	case "doctor":
		return a.doctorRunnerServices(in, dir, &env)
	default:
		return &env, result.Request(errors.New("unknown runner service operation"))
	}
}

func nativeRunnerArgs(profile config.NativeRunnerProfile) []string {
	args := []string{"--no-tui", "--runner-id", profile.RunnerID}
	if profile.DiscoverDirectories {
		args = append(args, "--discover-dirs")
	}
	if profile.DiscoverDepth != nil {
		args = append(args, "--discover-depth", strconv.Itoa(*profile.DiscoverDepth))
	}
	for _, directory := range profile.Directories {
		args = append(args, "--dir", directory)
	}
	if profile.RemoteControlTerminal {
		args = append(args, "--remote-control-terminal")
	}
	if profile.Share {
		args = append(args, "--share")
	}
	if profile.AmpEnv {
		args = append(args, "--amp-env")
	}
	if profile.Desktop {
		args = append(args, "--desktop")
	}
	if profile.RemoteControlPortals {
		args = append(args, "--remote-control-portals")
	}
	if profile.ShareNetwork {
		args = append(args, "--share-network")
	}
	if profile.AccountEmail != "" {
		args = append(args, "--runner-account-email", profile.AccountEmail)
	}
	return args
}

func sanitizedServicePath(value string) (string, error) {
	seen := make(map[string]struct{})
	paths := make([]string, 0)
	for _, path := range filepath.SplitList(value) {
		if path == "" || !filepath.IsAbs(path) {
			continue
		}
		path = filepath.Clean(path)
		if _, duplicate := seen[path]; duplicate || filepath.Base(path) == runnerBin {
			continue
		}
		seen[path] = struct{}{}
		paths = append(paths, path)
	}
	if len(paths) == 0 {
		return "", errors.New("PATH has no absolute entries; cannot install runner services")
	}
	return strings.Join(paths, string(os.PathListSeparator)), nil
}

func runnerEnvironment(ampPath, path string, profile config.NativeRunnerProfile) []string {
	var env []string
	if path != "" {
		env = append(env, "PATH="+path)
	}
	if profile.AccountEmail != "" {
		env = append(env, "AMUX_RUNNER_AMP="+ampPath, "AMUX_RUNNER_ACCOUNT_EMAIL="+profile.AccountEmail)
	}
	return env
}

func systemdRunnerServiceArtifact(ampPath, path string, profile config.NativeRunnerProfile) (string, error) {
	arguments := []string{systemdQuote(ampPath)}
	for _, argument := range nativeRunnerArgs(profile) {
		arguments = append(arguments, systemdQuote(argument))
	}
	workingDirectory, err := systemdPath(profile.StartupDirectory)
	if err != nil {
		return "", fmt.Errorf("runner profile %s startup_directory: %w", profile.Name, err)
	}
	environment := ""
	for _, assignment := range runnerEnvironment(ampPath, path, profile) {
		environment += "Environment=" + strings.ReplaceAll(systemdQuote(assignment), "$$", "$") + "\n"
	}
	return "[Unit]\nDescription=Amp native runner " + profile.Name + "\nWants=network-online.target\nAfter=network-online.target\n\n[Service]\nType=simple\n" + environment + "WorkingDirectory=" + workingDirectory + "\nExecStart=" + strings.Join(arguments, " ") + "\nRestart=always\nRestartSec=5s\n\n[Install]\nWantedBy=default.target\n", nil
}

func systemdPath(path string) (string, error) {
	if strings.HasSuffix(path, " ") || strings.HasSuffix(path, `\`) {
		return "", errors.New("systemd paths cannot end with a space or backslash")
	}
	var escaped strings.Builder
	for _, r := range path {
		switch {
		case r < 0x20 || r == 0x7f:
			return "", errors.New("systemd paths cannot contain control characters")
		case r == '%':
			escaped.WriteString("%%")
		default:
			escaped.WriteRune(r)
		}
	}
	return escaped.String(), nil
}

func launchdRunnerServiceArtifact(ampPath, path string, profile config.NativeRunnerProfile) string {
	var arguments strings.Builder
	arguments.WriteString("<string>" + html.EscapeString(ampPath) + "</string>")
	for _, argument := range nativeRunnerArgs(profile) {
		arguments.WriteString("<string>" + html.EscapeString(argument) + "</string>")
	}
	label := runnerServiceLabelPrefix + profile.Name
	environment := ""
	if env := runnerEnvironment(ampPath, path, profile); len(env) != 0 {
		environment = `<key>EnvironmentVariables</key><dict>`
		for _, assignment := range env {
			key, value, _ := strings.Cut(assignment, "=")
			environment += `<key>` + key + `</key><string>` + html.EscapeString(value) + `</string>`
		}
		environment += `</dict>`
	}
	return `<?xml version="1.0" encoding="UTF-8"?>` + "\n" +
		`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n" +
		`<plist version="1.0"><dict><key>Label</key><string>` + html.EscapeString(label) +
		`</string>` + environment + `<key>ProgramArguments</key><array>` + arguments.String() +
		`</array><key>WorkingDirectory</key><string>` + html.EscapeString(profile.StartupDirectory) +
		`</string><key>RunAtLoad</key><true/><key>KeepAlive</key><true/><key>ThrottleInterval</key><integer>5</integer><key>ProcessType</key><string>Background</string></dict></plist>` + "\n"
}

func runnerServiceArtifacts(dir config.Directory, ampPath, servicePath string, profiles []config.NativeRunnerProfile) (map[string][]byte, error) {
	artifacts := make(map[string][]byte, len(profiles))
	var serviceDir string
	if runnerServiceGOOS == "linux" {
		root, err := runnerServiceUserConfigDir()
		if err != nil || root == "" {
			home, homeErr := runnerServiceHome()
			if homeErr != nil {
				return nil, homeErr
			}
			root = filepath.Join(home, ".config")
		}
		serviceDir = filepath.Join(root, "systemd", "user")
	} else {
		home, err := runnerServiceHome()
		if err != nil {
			return nil, err
		}
		serviceDir = filepath.Join(home, "Library", "LaunchAgents")
	}
	for _, profile := range profiles {
		path := servicePath
		if profile.AccountEmail != "" {
			bin := filepath.Join(dir.Path, runnerBin)
			if strings.Contains(bin, ":") {
				return nil, errors.New("account-bound runner config directory cannot contain a PATH separator")
			}
			artifacts[filepath.Join(bin, "amp")] = []byte(runnerAmp)
			path = bin + ":" + servicePath
		}
		base := filepath.Join(serviceDir, runnerServiceLabelPrefix+profile.Name)
		if runnerServiceGOOS == "linux" {
			artifact, err := systemdRunnerServiceArtifact(ampPath, path, profile)
			if err != nil {
				return nil, err
			}
			artifacts[base+".service"] = []byte(artifact)
		} else {
			artifacts[base+".plist"] = []byte(launchdRunnerServiceArtifact(ampPath, path, profile))
		}
	}
	return artifacts, nil
}

func loadRunnerServiceMetadata(path string) (runnerServiceMetadata, error) {
	var metadata runnerServiceMetadata
	data, err := os.ReadFile(path)
	if err != nil {
		return metadata, err
	}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&metadata); err != nil {
		return metadata, err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return metadata, errors.New("runner service metadata has trailing data")
	}
	if metadata.SchemaVersion != 1 || (metadata.Platform != "linux" && metadata.Platform != "darwin") || !filepath.IsAbs(metadata.AmpPath) || metadata.Artifacts == nil {
		return metadata, errors.New("malformed runner service metadata")
	}
	if !sort.StringsAreSorted(metadata.Profiles) {
		return metadata, errors.New("runner service metadata profiles are not sorted")
	}
	seenProfiles := make(map[string]struct{}, len(metadata.Profiles))
	for _, profile := range metadata.Profiles {
		if _, duplicate := seenProfiles[profile]; duplicate || profile == "" {
			return metadata, errors.New("runner service metadata contains invalid profiles")
		}
		seenProfiles[profile] = struct{}{}
	}
	count := len(metadata.Artifacts)
	if _, ok := metadata.Artifacts[filepath.Join(filepath.Dir(path), runnerBin, "amp")]; ok {
		count--
	}
	if count != len(metadata.Profiles) || (!metadata.ActivationPending && len(metadata.PreviousArtifacts) != 0) {
		return metadata, errors.New("runner service metadata has inconsistent artifacts")
	}
	for i, path := range metadata.PendingArtifacts {
		if _, exists := metadata.Artifacts[path]; !metadata.ActivationPending || !exists || (i > 0 && metadata.PendingArtifacts[i-1] >= path) {
			return metadata, errors.New("runner service metadata has invalid pending artifacts")
		}
	}
	for path, artifactDigest := range metadata.Artifacts {
		if !filepath.IsAbs(path) || len(artifactDigest) != 64 {
			return metadata, errors.New("runner service metadata contains invalid artifacts")
		}
	}
	for path, artifactDigest := range metadata.PreviousArtifacts {
		if !filepath.IsAbs(path) || len(artifactDigest) != 64 {
			return metadata, errors.New("runner service metadata contains invalid previous artifacts")
		}
	}
	for _, profile := range metadata.Profiles {
		suffix := runnerServiceLabelPrefix + profile
		if metadata.Platform == "linux" {
			suffix += ".service"
		} else {
			suffix += ".plist"
		}
		found := false
		for path := range metadata.Artifacts {
			if filepath.Base(path) == suffix {
				found = true
				break
			}
		}
		if !found {
			return metadata, errors.New("runner service metadata profile does not match its artifact")
		}
	}
	return metadata, nil
}

func requireNativeRunnerServicesAbsent(dir config.Directory, operation, remediation string) error {
	path := dir.RunnerServicesPath()
	_, lstatErr := os.Lstat(path)
	if os.IsNotExist(lstatErr) {
		return nil
	}
	if lstatErr != nil {
		return fmt.Errorf("%s blocked because native runner service absence cannot be proven for %s: %w", operation, path, lstatErr)
	}
	_, err := loadRunnerServiceMetadata(path)
	if err != nil {
		return fmt.Errorf("%s blocked because native runner service absence cannot be proven for %s: %w; %s", operation, path, err, remediation)
	}
	return fmt.Errorf("%s blocked while native runner services are installed or activation pending; %s", operation, remediation)
}

func loadLegacyRunnerRowsForCollision(path string) ([]config.RunnerRow, error) {
	if _, err := os.Lstat(path); os.IsNotExist(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return config.ParseRunners(file)
}

func preflightRunnerServiceInstallCoexistence(dir config.Directory, profiles []config.NativeRunnerProfile) error {
	maintenancePath := dir.MaintenancePath()
	maintenance, err := loadMaintenance(maintenancePath)
	if err == nil && maintenance.Owner == "self" {
		return errors.New("runner service install blocked while self-owned legacy maintenance is installed or activation pending; remove legacy maintenance before activating native services, or reinstall it with --update-owner external for the compatibility tail")
	}
	if errors.Is(err, os.ErrNotExist) {
		if _, lstatErr := os.Lstat(maintenancePath); lstatErr == nil {
			return fmt.Errorf("inspect legacy maintenance before runner service install: metadata entry %s exists but its target is unavailable: %w", maintenancePath, err)
		} else if !os.IsNotExist(lstatErr) {
			return fmt.Errorf("inspect legacy maintenance before runner service install: %w", lstatErr)
		}
	} else if err != nil {
		return fmt.Errorf("inspect legacy maintenance before runner service install: %w", err)
	}

	registryPath := dir.RunnersPath()
	legacyRows, err := loadLegacyRunnerRowsForCollision(registryPath)
	if err != nil {
		return fmt.Errorf("inspect legacy runner IDs before runner service install: %w", err)
	}
	nativeIDs := make(map[string]config.NativeRunnerProfile, len(profiles))
	for _, profile := range profiles {
		nativeIDs[strings.ToLower(profile.RunnerID)] = profile
	}
	for _, row := range legacyRows {
		workdir, err := filepath.EvalSymlinks(row.Workdir)
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("inspect legacy runner workdir %s before runner service install: %w", row.Workdir, err)
		}
		for _, profile := range profiles {
			if profile.StartupDirectory == row.Workdir || (err == nil && profile.StartupDirectory == workdir) {
				return fmt.Errorf("runner service install blocked: native profile %q startup_directory conflicts with retained legacy runners.tsv workdir %s; use a dedicated startup directory and serve the legacy workdir through dirs", profile.Name, row.Workdir)
			}
		}
		if row.RunnerID == "" {
			continue
		}
		if profile, collision := nativeIDs[strings.ToLower(row.RunnerID)]; collision {
			return fmt.Errorf("runner service install blocked: native profile %q runner ID %q conflicts case-insensitively with legacy runners.tsv ID %q for %s; assign distinct runner IDs without rewriting the legacy registry", profile.Name, profile.RunnerID, row.RunnerID, row.Workdir)
		}
	}
	return nil
}

func runnerServiceCall(name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), runnerServiceTimeout)
	defer cancel()
	output, err := runnerServiceExec(ctx, name, args...)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return output, fmt.Errorf("command timed out after %s: %w", runnerServiceTimeout, ctx.Err())
	}
	return output, err
}

func verifyOwnedRunnerServiceArtifacts(metadata runnerServiceMetadata) error {
	paths := make(map[string]struct{}, len(metadata.Artifacts)+len(metadata.PreviousArtifacts))
	for path := range metadata.PreviousArtifacts {
		paths[path] = struct{}{}
	}
	for path := range metadata.Artifacts {
		paths[path] = struct{}{}
	}
	for path := range paths {
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		actual := digest(data)
		currentDigest, current := metadata.Artifacts[path]
		previousDigest, previous := metadata.PreviousArtifacts[path]
		if (!current || actual != currentDigest) && (!metadata.ActivationPending || !previous || actual != previousDigest) {
			return fmt.Errorf("refusing to modify unrecognized runner service artifact %s", path)
		}
	}
	return nil
}

func runnerServiceOwnedArtifacts(metadata runnerServiceMetadata) (map[string]string, error) {
	owned := make(map[string]string, len(metadata.Artifacts)+len(metadata.PreviousArtifacts))
	for path, artifactDigest := range metadata.Artifacts {
		owned[path] = artifactDigest
	}
	for path, artifactDigest := range metadata.PreviousArtifacts {
		if _, current := owned[path]; !current {
			owned[path] = artifactDigest
		}
	}
	for path := range owned {
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		actual := digest(data)
		currentDigest, current := metadata.Artifacts[path]
		previousDigest, previous := metadata.PreviousArtifacts[path]
		if (!current || actual != currentDigest) && (!metadata.ActivationPending || !previous || actual != previousDigest) {
			return nil, fmt.Errorf("refusing to modify unrecognized runner service artifact %s", path)
		}
		owned[path] = actual
	}
	return owned, nil
}

func artifactDigests(artifacts map[string][]byte) map[string]string {
	digests := make(map[string]string, len(artifacts))
	for path, data := range artifacts {
		digests[path] = digest(data)
	}
	return digests
}

func (a app) installRunnerServices(in invocation, dir config.Directory, env *result.Envelope) (*result.Envelope, error) {
	if in.DeferRestart && runnerServiceGOOS != "linux" {
		return env, result.Preflight(errors.New("--defer-restart is supported only on Linux"))
	}
	configuration, err := config.LoadNativeRunners(dir.NativeRunnersPath())
	if err != nil {
		return env, result.Preflight(fmt.Errorf("load %s: %w", dir.NativeRunnersPath(), err))
	}
	if len(configuration.Runners) == 0 {
		return env, result.Preflight(errors.New("native-runners.json must contain at least one runner profile"))
	}
	if err := preflightRunnerServiceInstallCoexistence(dir, configuration.Runners); err != nil {
		return env, result.Preflight(err)
	}
	installPath, err := sanitizedServicePath(os.Getenv("PATH"))
	if err != nil {
		return env, result.Preflight(err)
	}
	ampPath, err := runnerServiceLookPath("amp")
	// A reinstall from a bound session must not install its own wrapper as Amp.
	if err == nil && filepath.Base(filepath.Dir(ampPath)) == runnerBin {
		for _, entry := range filepath.SplitList(installPath) {
			ampPath, err = runnerServiceLookPath(filepath.Join(entry, "amp"))
			if err == nil {
				break
			}
		}
	}
	if err != nil {
		return env, result.Preflight(fmt.Errorf("resolve Amp: %w", err))
	}
	ampPath, err = canonicalExecutable(ampPath)
	if err != nil {
		return env, result.Preflight(err)
	}
	artifacts, err := runnerServiceArtifacts(dir, ampPath, installPath, configuration.Runners)
	if err != nil {
		return env, result.Preflight(err)
	}
	prior, priorErr := loadRunnerServiceMetadata(dir.RunnerServicesPath())
	owned := map[string]string{}
	if priorErr == nil {
		if prior.Platform != runnerServiceGOOS {
			return env, result.Preflight(fmt.Errorf("installed runner services target %s; remove them before installing for %s", prior.Platform, runnerServiceGOOS))
		}
		owned, err = runnerServiceOwnedArtifacts(prior)
		if err != nil {
			return env, result.Preflight(err)
		}
	} else if !os.IsNotExist(priorErr) {
		return env, result.Preflight(fmt.Errorf("load runner service metadata: %w", priorErr))
	}
	for path := range artifacts {
		_, readErr := os.ReadFile(path)
		if readErr == nil {
			if _, previouslyOwned := owned[path]; !previouslyOwned {
				return env, result.Preflight(fmt.Errorf("refusing to overwrite unrecognized runner service artifact %s", path))
			}
		} else if !os.IsNotExist(readErr) {
			return env, result.Preflight(readErr)
		}
	}
	desiredDigests := artifactDigests(artifacts)
	installArtifacts := make(map[string][]byte)
	removeArtifacts := make(map[string]string)
	for path, data := range artifacts {
		actual, readErr := os.ReadFile(path)
		ownedDigest, previouslyOwned := owned[path]
		// Digest differences also preserve uncertainty for old metadata and for
		// profiles reintroduced after a failed removal. The pending list alone
		// does not include those removed profiles.
		pending := prior.ActivationPending && (slices.Contains(prior.PendingArtifacts, path) ||
			prior.PreviousArtifacts[path] != prior.Artifacts[path])
		unchanged := priorErr == nil && !pending && previouslyOwned && readErr == nil && ownedDigest == desiredDigests[path] && digest(actual) == desiredDigests[path]
		if unchanged && !runnerServiceArtifactActive(runnerServiceGOOS, path) {
			unchanged = false
		}
		if !unchanged {
			installArtifacts[path] = data
		}
	}
	for path, artifactDigest := range owned {
		if _, retained := artifacts[path]; !retained {
			removeArtifacts[path] = artifactDigest
		}
	}
	if in.DeferRestart && len(removeArtifacts) != 0 {
		return env, result.Preflight(errors.New("--defer-restart cannot remove services or the account wrapper; retain all installed profiles and any required wrapper"))
	}
	installPaths := sortedArtifactPaths(installArtifacts)
	removePaths := sortedDigestPaths(removeArtifacts)
	outcomes := make([]result.Outcome, 0, len(installPaths)+len(removePaths))
	for _, path := range removePaths {
		if isRunnerWrapper(path) {
			outcomes = append(outcomes, result.Outcome{Resource: result.ConfigResource(path), Action: "remove-runner-wrapper", Message: "remove runner account wrapper " + path})
			continue
		}
		outcomes = append(outcomes, result.Outcome{Resource: result.ConfigResource(path), Action: "remove-runner-service", Message: "stop and remove native Amp runner service " + path})
	}
	for _, path := range installPaths {
		if isRunnerWrapper(path) {
			outcomes = append(outcomes, result.Outcome{Resource: result.ConfigResource(path), Action: "install-runner-wrapper", Message: "install runner account wrapper " + path})
			continue
		}
		action, message := "install-runner-service", "install and start native Amp runner service "+path
		if _, replacing := owned[path]; replacing {
			action, message = "replace-runner-service", "replace and restart native Amp runner service "+path
			if in.DeferRestart {
				action, message = "defer-runner-service-restart", "update native Amp runner service without stopping it; running process keeps its configuration until next restart: "+path
			}
		}
		outcomes = append(outcomes, result.Outcome{Resource: result.ConfigResource(path), Action: action, Message: message})
	}
	if len(outcomes) == 0 {
		if prior.ActivationPending {
			outcomes = append(outcomes, result.Outcome{Resource: result.ConfigResource(dir.RunnerServicesPath()), Action: "complete-runner-service-activation", Message: "clear pending activation metadata; runner services already match native-runners.json and are active"})
		} else {
			env.Skipped = append(env.Skipped, result.Outcome{Resource: result.ConfigResource(dir.RunnerServicesPath()), Action: "install-runner-services", Message: "runner services already match native-runners.json"})
		}
	}
	if in.Options.DryRun {
		env.Planned = append(env.Planned, outcomes...)
		if !in.Options.JSON {
			for _, out := range outcomes {
				fmt.Fprintln(a.stdout, out.Message)
			}
		}
		return env, nil
	}
	if len(outcomes) == 0 {
		return env, nil
	}
	profiles := make([]string, 0, len(configuration.Runners))
	for _, profile := range configuration.Runners {
		profiles = append(profiles, profile.Name)
	}
	sort.Strings(profiles)
	metadata := runnerServiceMetadata{SchemaVersion: 1, Platform: runnerServiceGOOS, AmpPath: ampPath, Path: installPath, Profiles: profiles, Artifacts: desiredDigests, ActivationPending: true, PendingArtifacts: installPaths, PreviousArtifacts: owned}
	if err := atomicJSON(dir.RunnerServicesPath(), metadata); err != nil {
		return env, result.Runtime(err)
	}
	affected := make(map[string]string, len(removeArtifacts)+len(installArtifacts))
	for path, artifactDigest := range removeArtifacts {
		affected[path] = artifactDigest
	}
	for path := range installArtifacts {
		if artifactDigest, exists := owned[path]; exists && !in.DeferRestart {
			affected[path] = artifactDigest
		}
	}
	if len(affected) != 0 {
		if err := deactivateRunnerServices(runnerServiceMetadata{Platform: runnerServiceGOOS, Artifacts: affected}); err != nil {
			return env, result.Runtime(err)
		}
	}
	for path := range removeArtifacts {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return env, result.Runtime(err)
		}
	}
	for path, data := range installArtifacts {
		mode := os.FileMode(0o600)
		if isRunnerWrapper(path) {
			mode = 0o700
		}
		if err := atomicWrite(path, data, mode); err != nil {
			return env, result.Runtime(err)
		}
	}
	if runnerServiceGOOS == "linux" && len(removeArtifacts) != 0 && len(installArtifacts) == 0 {
		if output, err := runnerServiceCall("systemctl", "--user", "daemon-reload"); err != nil {
			return env, result.Runtime(fmt.Errorf("systemctl daemon-reload: %s: %w", strings.TrimSpace(string(output)), err))
		}
	}
	if len(installArtifacts) != 0 {
		if err := activateRunnerServices(runnerServiceMetadata{Platform: runnerServiceGOOS, Artifacts: artifactDigests(installArtifacts)}); err != nil {
			return env, result.Runtime(err)
		}
	}
	metadata.ActivationPending = false
	metadata.PendingArtifacts = nil
	metadata.PreviousArtifacts = nil
	if err := atomicJSON(dir.RunnerServicesPath(), metadata); err != nil {
		return env, result.Runtime(err)
	}
	env.Successful = append(env.Successful, outcomes...)
	if !in.Options.JSON {
		for _, out := range outcomes {
			fmt.Fprintln(a.stdout, out.Message)
		}
	}
	return env, nil
}

func sortedArtifactPaths(artifacts map[string][]byte) []string {
	paths := make([]string, 0, len(artifacts))
	for path := range artifacts {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return paths
}

func sortedDigestPaths(artifacts map[string]string) []string {
	paths := make([]string, 0, len(artifacts))
	for path := range artifacts {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return paths
}

func isRunnerWrapper(path string) bool {
	return filepath.Base(path) == "amp" && filepath.Base(filepath.Dir(path)) == runnerBin
}

func (metadata runnerServiceMetadata) servicePaths() []string {
	return slices.DeleteFunc(sortedDigestPaths(metadata.Artifacts), isRunnerWrapper)
}

func activateRunnerServices(metadata runnerServiceMetadata) error {
	paths := metadata.servicePaths()
	if len(paths) == 0 {
		return nil
	}
	if metadata.Platform == "linux" {
		if output, err := runnerServiceCall("systemctl", "--user", "daemon-reload"); err != nil {
			return fmt.Errorf("systemctl daemon-reload: %s: %w", strings.TrimSpace(string(output)), err)
		}
		for _, path := range paths {
			if output, err := runnerServiceCall("systemctl", "--user", "enable", "--now", filepath.Base(path)); err != nil {
				return fmt.Errorf("systemctl enable %s: %s: %w", filepath.Base(path), strings.TrimSpace(string(output)), err)
			}
		}
		return nil
	}
	domain := "gui/" + fmt.Sprint(os.Getuid())
	for _, path := range paths {
		if output, err := runnerServiceCall("launchctl", "bootstrap", domain, path); err != nil {
			return fmt.Errorf("launchctl bootstrap %s: %s: %w", path, strings.TrimSpace(string(output)), err)
		}
	}
	return nil
}

func deactivateRunnerServices(metadata runnerServiceMetadata) error {
	paths := metadata.servicePaths()
	if metadata.Platform == "linux" {
		for _, path := range paths {
			output, err := runnerServiceCall("systemctl", "--user", "disable", "--now", filepath.Base(path))
			if err != nil && !systemdUnitAbsent(append(output, []byte(err.Error())...)) {
				return fmt.Errorf("systemctl disable %s: %s: %w", filepath.Base(path), strings.TrimSpace(string(output)), err)
			}
		}
		return nil
	}
	domain := "gui/" + fmt.Sprint(os.Getuid())
	for _, path := range paths {
		label := strings.TrimSuffix(filepath.Base(path), ".plist")
		target := domain + "/" + label
		output, err := runnerServiceCall("launchctl", "print", target)
		if err != nil {
			if benignNotLoaded(output) || benignNotLoaded([]byte(err.Error())) {
				continue
			}
			return fmt.Errorf("launchctl print %s: %s: %w", target, strings.TrimSpace(string(output)), err)
		}
		output, err = runnerServiceCall("launchctl", "bootout", target)
		if err != nil {
			verifyOutput, verifyErr := runnerServiceCall("launchctl", "print", target)
			if verifyErr != nil && (benignNotLoaded(verifyOutput) || benignNotLoaded([]byte(verifyErr.Error()))) {
				continue
			}
			return fmt.Errorf("launchctl bootout %s: %s: %w", target, strings.TrimSpace(string(output)), err)
		}
		if err := waitRunnerServiceAbsent(target); err != nil {
			return err
		}
	}
	return nil
}

// Do not replace an artifact or bootstrap its label until launchd reports it
// absent. A successful bootout alone is not an observation of that state.
func waitRunnerServiceAbsent(target string) error {
	ctx, cancel := context.WithTimeout(context.Background(), runnerServiceTimeout)
	defer cancel()
	for {
		output, err := runnerServiceExec(ctx, "launchctl", "print", target)
		if ctx.Err() != nil {
			return fmt.Errorf("waiting for launchctl removal of %s: %w", target, ctx.Err())
		}
		if err != nil {
			if benignNotLoaded(output) || benignNotLoaded([]byte(err.Error())) {
				return nil
			}
			return fmt.Errorf("launchctl print while waiting for removal of %s: %s: %w", target, strings.TrimSpace(string(output)), err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for launchctl removal of %s: %w", target, ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (a app) removeRunnerServices(in invocation, dir config.Directory, env *result.Envelope) (*result.Envelope, error) {
	metadata, err := loadRunnerServiceMetadata(dir.RunnerServicesPath())
	if os.IsNotExist(err) {
		env.Skipped = append(env.Skipped, result.Outcome{Resource: result.ConfigResource(dir.RunnerServicesPath()), Action: "remove-runner-services", Message: "runner services already absent"})
		return env, nil
	}
	if err != nil {
		return env, result.Preflight(fmt.Errorf("load runner service metadata: %w", err))
	}
	owned, err := runnerServiceOwnedArtifacts(metadata)
	if err != nil {
		return env, result.Preflight(err)
	}
	paths := sortedDigestPaths(owned)
	outcomes := make([]result.Outcome, 0, len(paths))
	for _, path := range paths {
		out := result.Outcome{Resource: result.ConfigResource(path), Action: "remove-runner-service", Message: "remove native Amp runner service " + path}
		if isRunnerWrapper(path) {
			out.Action, out.Message = "remove-runner-wrapper", "remove runner account wrapper "+path
		}
		if in.Options.DryRun {
			env.Planned = append(env.Planned, out)
			if !in.Options.JSON {
				fmt.Fprintln(a.stdout, out.Message)
			}
		} else {
			outcomes = append(outcomes, out)
		}
	}
	if in.Options.DryRun {
		return env, nil
	}
	if err := deactivateRunnerServices(runnerServiceMetadata{Platform: metadata.Platform, Artifacts: owned}); err != nil {
		return env, result.Runtime(err)
	}
	for path := range owned {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return env, result.Runtime(err)
		}
	}
	if metadata.Platform == "linux" {
		if output, err := runnerServiceCall("systemctl", "--user", "daemon-reload"); err != nil {
			return env, result.Runtime(fmt.Errorf("systemctl daemon-reload: %s: %w", strings.TrimSpace(string(output)), err))
		}
	}
	if err := os.Remove(dir.RunnerServicesPath()); err != nil && !os.IsNotExist(err) {
		return env, result.Runtime(err)
	}
	env.Successful = append(env.Successful, outcomes...)
	if !in.Options.JSON {
		for _, out := range outcomes {
			fmt.Fprintln(a.stdout, out.Message)
		}
	}
	return env, nil
}

func (a app) doctorRunnerServices(in invocation, dir config.Directory, env *result.Envelope) (*result.Envelope, error) {
	configuration, configErr := config.LoadNativeRunners(dir.NativeRunnersPath())
	metadata, metadataErr := loadRunnerServiceMetadata(dir.RunnerServicesPath())
	if configErr != nil {
		return env, result.Preflight(fmt.Errorf("load %s: %w", dir.NativeRunnersPath(), configErr))
	}
	if metadataErr != nil {
		return env, result.Preflight(fmt.Errorf("load runner service metadata: %w", metadataErr))
	}
	if metadata.Platform != runnerServiceGOOS {
		return env, result.Preflight(fmt.Errorf("runner services target %s, not %s", metadata.Platform, runnerServiceGOOS))
	}
	if metadata.ActivationPending {
		return env, result.Preflight(errors.New("runner service installation was interrupted; rerun amux runner service install with the same options, including --defer-restart to preserve running services"))
	}
	if err := verifyOwnedRunnerServiceArtifacts(metadata); err != nil {
		return env, result.Preflight(err)
	}
	if err := verifyInstalledRunnerServiceArtifacts(metadata); err != nil {
		return env, result.Preflight(err)
	}
	profiles := make([]string, 0, len(configuration.Runners))
	for _, profile := range configuration.Runners {
		profiles = append(profiles, profile.Name)
	}
	sort.Strings(profiles)
	if !slices.Equal(profiles, metadata.Profiles) {
		return env, result.Preflight(errors.New("runner service installation does not match native-runners.json; reinstall services"))
	}
	expected, err := runnerServiceArtifacts(dir, metadata.AmpPath, metadata.Path, configuration.Runners)
	if err != nil {
		return env, result.Preflight(err)
	}
	expectedDigests := make(map[string]string, len(expected))
	for path, data := range expected {
		expectedDigests[path] = digest(data)
	}
	if !maps.Equal(expectedDigests, metadata.Artifacts) {
		return env, result.Preflight(errors.New("runner service installation does not match native-runners.json; reinstall services"))
	}
	if err := checkRunnerServicesActive(metadata); err != nil {
		return env, result.Preflight(err)
	}
	for _, profile := range configuration.Runners {
		discoveryDepth := "off"
		if profile.DiscoverDirectories {
			discoveryDepth = "default"
		}
		if profile.DiscoverDepth != nil {
			discoveryDepth = strconv.Itoa(*profile.DiscoverDepth)
		}
		account := profile.AccountEmail
		if account == "" {
			account = "active-at-startup"
		}
		out := result.Outcome{Resource: result.ConfigResource(dir.NativeRunnersPath()), Action: "doctor-runner-service", Message: fmt.Sprintf("runner profile %s serves startup=%s discover=%t discovery-depth=%s explicit-dirs=%d share=%t configured-account=%s", profile.Name, profile.StartupDirectory, profile.DiscoverDirectories, discoveryDepth, len(profile.Directories), profile.Share, account)}
		env.Successful = append(env.Successful, out)
		if !in.Options.JSON {
			fmt.Fprintln(a.stdout, out.Message)
		}
	}
	return env, nil
}

func verifyInstalledRunnerServiceArtifacts(metadata runnerServiceMetadata) error {
	for path, expected := range metadata.Artifacts {
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			return fmt.Errorf("runner service artifact is missing: %s", path)
		}
		if err != nil {
			return err
		}
		if digest(data) != expected {
			return fmt.Errorf("runner service artifact does not match installed metadata: %s", path)
		}
		if isRunnerWrapper(path) && !runnerServiceArtifactActive(metadata.Platform, path) {
			return fmt.Errorf("runner account wrapper is not executable: %s", path)
		}
	}
	return nil
}

func checkRunnerServicesActive(metadata runnerServiceMetadata) error {
	paths := metadata.servicePaths()
	if metadata.Platform == "linux" {
		for _, path := range paths {
			unit := filepath.Base(path)
			if output, err := runnerServiceCall("systemctl", "--user", "is-enabled", unit); err != nil {
				return fmt.Errorf("runner service %s is not enabled: %s: %w", unit, strings.TrimSpace(string(output)), err)
			}
			if output, err := runnerServiceCall("systemctl", "--user", "is-active", unit); err != nil {
				return fmt.Errorf("runner service %s is not active: %s: %w", unit, strings.TrimSpace(string(output)), err)
			}
		}
		return nil
	}
	domain := "gui/" + fmt.Sprint(os.Getuid())
	for _, profile := range metadata.Profiles {
		label := runnerServiceLabelPrefix + profile
		output, err := runnerServiceCall("launchctl", "print", domain+"/"+label)
		if err != nil {
			return fmt.Errorf("runner service %s is not loaded: %s: %w", label, strings.TrimSpace(string(output)), err)
		}
		if !strings.Contains(string(output), "state = running") {
			return fmt.Errorf("runner service %s is loaded but not running", label)
		}
	}
	return nil
}

func runnerServiceArtifactActive(platform, path string) bool {
	if isRunnerWrapper(path) {
		_, err := exec.LookPath(path)
		return err == nil
	}
	if platform == "linux" {
		unit := filepath.Base(path)
		if _, err := runnerServiceCall("systemctl", "--user", "is-enabled", unit); err != nil {
			return false
		}
		_, err := runnerServiceCall("systemctl", "--user", "is-active", unit)
		return err == nil
	}
	label := strings.TrimSuffix(filepath.Base(path), ".plist")
	output, err := runnerServiceCall("launchctl", "print", "gui/"+fmt.Sprint(os.Getuid())+"/"+label)
	return err == nil && strings.Contains(string(output), "state = running")
}
