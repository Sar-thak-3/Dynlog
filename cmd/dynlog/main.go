package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Sar-thak-3/Dynlog/compiler"
)

const defaultRuntimeImport = "github.com/Sar-thak-3/Dynlog/runtime"

type listedModule struct {
	Path string `json:"Path"`
	Main bool   `json:"Main"`
}

type listedPackage struct {
	Dir        string        `json:"Dir"`
	ImportPath string        `json:"ImportPath"`
	GoFiles    []string      `json:"GoFiles"`
	CgoFiles   []string      `json:"CgoFiles"`
	Module     *listedModule `json:"Module"`
}

type overlay struct {
	Replace map[string]string `json:"Replace"`
}

type preparedBuild struct {
	tmpDir       string
	overlay      string
	manifest     compiler.Manifest
	pkg          listedPackage
	packageCount int
	probeCount   int
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "build":
		err = runBuild(os.Args[2:])
	case "test":
		err = runTest(os.Args[2:])
	case "version":
		fmt.Println("dynlog dev (MVP)")
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "dynlog:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `DynLog MVP

Usage:
  dynlog build [flags] <single-go-package>
  dynlog test [DynLog flags] -- <go-test-flags> <single-go-package>
  dynlog version

Build flags:
  -o                 output binary (default ./dynlog-app)
  -manifest          probe manifest output (default <binary>.dynlog.json)
  -runtime-import    runtime package import path
  -tags              comma-separated Go build tags
  -include           regex of function names to instrument (default all)
  -ldflags           go build -ldflags, e.g. "-s -w" to strip symbols/DWARF
  -trimpath          go build -trimpath
  -output            where events go by default: stderr (shared with the app's
                     logs, the default) | stdout | separate (./dynlog-events.jsonl)
                     | <file path>. DYNLOG_OUTPUT overrides it at start-up and
                     POST /v1/output (dl output) while running.

Test flags:
  -manifest          optional probe manifest output
  -runtime-import    runtime package import path
  -tags              comma-separated Go build tags
  -include           regex of function names to instrument (default all)

Examples:
  dynlog build -o ./bin/payment ./examples/payment
  dynlog test -runtime-import github.com/Sar-thak-3/Dynlog/runtime -- -run '^$' -bench BenchmarkProcessPayment -benchmem -count=10 ./examples/payment`)
}

func runBuild(args []string) error {
	flags := flag.NewFlagSet("build", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	output := flags.String("o", "./dynlog-app", "output binary")
	manifestPath := flags.String("manifest", "", "probe manifest output")
	runtimeImport := flags.String("runtime-import", defaultRuntimeImport, "runtime package import path")
	tags := flags.String("tags", "", "comma-separated build tags")
	include := flags.String("include", "", "regex of functions to instrument (default: all functions)")
	ldflags := flags.String("ldflags", "", "passed to go build -ldflags (e.g. \"-s -w\" to strip)")
	trimpath := flags.Bool("trimpath", false, "passed to go build -trimpath")
	eventOutput := flags.String("output", "", "default event output compiled into the binary: stderr | stdout | separate | <file path> (DYNLOG_OUTPUT overrides at run time)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *eventOutput != "" {
		if strings.ContainsAny(*eventOutput, "'\"\n") {
			return errors.New("-output must not contain quotes or newlines")
		}
		setDefault := fmt.Sprintf("-X '%s.defaultOutput=%s'", *runtimeImport, *eventOutput)
		*ldflags = strings.TrimSpace(*ldflags + " " + setDefault)
	}
	if flags.NArg() != 1 {
		return errors.New("exactly one Go package must be supplied; multi-package builds are not supported yet")
	}

	prepared, err := prepareInstrumentation(flags.Arg(0), *tags, *runtimeImport, *include)
	if err != nil {
		return err
	}
	defer os.RemoveAll(prepared.tmpDir)

	// The build ID ties the binary to its manifest: both carry it, and a
	// centralised probe list names it so each pod applies only its own build's
	// probes. It is a hash of the probes, so the same source gives the same ID.
	prepared.manifest.BuildID = buildID(prepared.manifest)
	*ldflags = strings.TrimSpace(*ldflags + fmt.Sprintf(" -X '%s.buildID=%s'", *runtimeImport, prepared.manifest.BuildID))

	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	absOutput, err := filepath.Abs(*output)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(absOutput), 0o755); err != nil {
		return err
	}
	buildArgs := []string{"build", "-overlay", prepared.overlay, "-o", absOutput}
	if *tags != "" {
		buildArgs = append(buildArgs, "-tags", *tags)
	}
	if *ldflags != "" {
		buildArgs = append(buildArgs, "-ldflags", *ldflags)
	}
	if *trimpath {
		buildArgs = append(buildArgs, "-trimpath")
	}
	buildArgs = append(buildArgs, flags.Arg(0))
	buildCmd := exec.Command("go", buildArgs...)
	buildCmd.Dir = cwd
	buildCmd.Stdout = os.Stdout
	buildCmd.Stderr = os.Stderr
	fmt.Fprintf(os.Stderr, "DynLog: instrumenting package %s...\n", prepared.pkg.ImportPath)
	if err := buildCmd.Run(); err != nil {
		return fmt.Errorf("instrumented go build failed: %w", err)
	}

	if *manifestPath == "" {
		*manifestPath = absOutput + ".dynlog.json"
	}
	absManifest, err := filepath.Abs(*manifestPath)
	if err != nil {
		return err
	}
	if err := compiler.WriteManifest(absManifest, prepared.manifest); err != nil {
		return fmt.Errorf("write manifest: %w", err)
	}
	outputDefault := *eventOutput
	if outputDefault == "" {
		outputDefault = "stderr (shared with the application's output)"
	}
	fmt.Fprintf(os.Stderr, "DynLog: build complete\n  binary:   %s\n  manifest: %s\n  build id: %s\n  packages: %d\n  probes:   %d\n  events:   %s\n", absOutput, absManifest, prepared.manifest.BuildID, prepared.packageCount, prepared.probeCount, outputDefault)
	fmt.Fprintln(os.Stderr, "DynLog: source files were not modified; generated changes were supplied through a Go build overlay.")
	return nil
}

func runTest(args []string) error {
	separator := -1
	for i, arg := range args {
		if arg == "--" {
			separator = i
			break
		}
	}
	if separator < 0 || separator == len(args)-1 {
		return errors.New("use: dynlog test [DynLog flags] -- <go-test-flags> <single-go-package>")
	}
	flags := flag.NewFlagSet("test", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	manifestPath := flags.String("manifest", "", "optional probe manifest output")
	runtimeImport := flags.String("runtime-import", defaultRuntimeImport, "runtime package import path")
	tags := flags.String("tags", "", "comma-separated Go build tags")
	include := flags.String("include", "", "regex of functions to instrument (default: all functions)")
	if err := flags.Parse(args[:separator]); err != nil {
		return err
	}
	goTestArgs := append([]string{}, args[separator+1:]...)
	if len(goTestArgs) == 0 {
		return errors.New("missing go test arguments and package")
	}
	target := goTestArgs[len(goTestArgs)-1]
	goTestArgs = goTestArgs[:len(goTestArgs)-1]

	prepared, err := prepareInstrumentation(target, *tags, *runtimeImport, *include)
	if err != nil {
		return err
	}
	defer os.RemoveAll(prepared.tmpDir)

	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	cmdArgs := []string{"test", "-overlay", prepared.overlay}
	if *tags != "" {
		cmdArgs = append(cmdArgs, "-tags", *tags)
	}
	cmdArgs = append(cmdArgs, goTestArgs...)
	cmdArgs = append(cmdArgs, target)
	cmd := exec.Command("go", cmdArgs...)
	cmd.Dir = cwd
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	fmt.Fprintf(os.Stderr, "DynLog: running instrumented tests for %s (%d first-party packages, %d probes)...\n", prepared.pkg.ImportPath, prepared.packageCount, prepared.probeCount)
	if err := cmd.Run(); err != nil {
		return err
	}
	if *manifestPath != "" {
		abs, err := filepath.Abs(*manifestPath)
		if err != nil {
			return err
		}
		if err := compiler.WriteManifest(abs, prepared.manifest); err != nil {
			return err
		}
	}
	return nil
}

func prepareInstrumentation(target, tags, runtimeImport, includePattern string) (*preparedBuild, error) {
	var include *regexp.Regexp
	if includePattern != "" {
		compiled, err := regexp.Compile(includePattern)
		if err != nil {
			return nil, fmt.Errorf("invalid -include regular expression: %w", err)
		}
		include = compiled
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	listArgs := []string{"list", "-json"}
	if tags != "" {
		listArgs = append(listArgs, "-tags", tags)
	}
	listArgs = append(listArgs, target)
	listCmd := exec.Command("go", listArgs...)
	listCmd.Dir = cwd
	listOutput, err := listCmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("go list failed: %w\n%s", err, strings.TrimSpace(string(listOutput)))
	}
	var root listedPackage
	rootDecoder := json.NewDecoder(strings.NewReader(string(listOutput)))
	if err := rootDecoder.Decode(&root); err != nil {
		return nil, fmt.Errorf("decode go list result: %w", err)
	}
	var extra any
	if err := rootDecoder.Decode(&extra); err != io.EOF {
		return nil, errors.New("target must resolve to exactly one package; use an executable package such as ./cmd/service")
	}
	if root.Dir == "" || root.ImportPath == "" {
		return nil, errors.New("go list did not return a usable package")
	}

	depsArgs := []string{"list", "-deps", "-json"}
	if tags != "" {
		depsArgs = append(depsArgs, "-tags", tags)
	}
	depsArgs = append(depsArgs, target)
	depsCmd := exec.Command("go", depsArgs...)
	depsCmd.Dir = cwd
	depsOutput, err := depsCmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("go list -deps failed: %w\n%s", err, strings.TrimSpace(string(depsOutput)))
	}
	decoder := json.NewDecoder(strings.NewReader(string(depsOutput)))
	var packages []listedPackage
	for {
		var item listedPackage
		err := decoder.Decode(&item)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("decode dependency package: %w", err)
		}
		isFirstParty := item.ImportPath == root.ImportPath
		if root.Module != nil && item.Module != nil && item.Module.Main {
			isFirstParty = true
		}
		if isFirstParty && item.ImportPath != runtimeImport && len(item.GoFiles) > 0 {
			packages = append(packages, item)
		}
	}
	if len(packages) == 0 {
		packages = append(packages, root)
	}

	tmpDir, err := os.MkdirTemp("", "dynlog-build-*")
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*preparedBuild, error) { _ = os.RemoveAll(tmpDir); return nil, err }
	replacements := make(map[string]string)
	manifest := compiler.Manifest{SchemaVersion: 1, Generator: "dynlog-mvp", Package: root.ImportPath, BuildMode: "statement-boundary"}
	for packageIndex, pkg := range packages {
		manifest.Packages = append(manifest.Packages, pkg.ImportPath)
		if len(pkg.CgoFiles) > 0 {
			fmt.Fprintf(os.Stderr, "DynLog: note: skipping %d cgo source file(s) in %s\n", len(pkg.CgoFiles), pkg.ImportPath)
		}
		for fileIndex, name := range pkg.GoFiles {
			sourcePath := filepath.Join(pkg.Dir, name)
			source, err := os.ReadFile(sourcePath)
			if err != nil {
				return fail(fmt.Errorf("read %s: %w", sourcePath, err))
			}
			result, err := compiler.InstrumentFile(sourcePath, source, compiler.Options{RuntimeImport: runtimeImport, PackageImport: pkg.ImportPath, RootDir: cwd, Include: include})
			if err != nil {
				return fail(fmt.Errorf("instrument %s: %w", sourcePath, err))
			}
			if !result.Changed {
				continue
			}
			generatedPath := filepath.Join(tmpDir, fmt.Sprintf("%04d_%04d_%s", packageIndex, fileIndex, filepath.Base(name)))
			if err := os.WriteFile(generatedPath, result.Source, 0o600); err != nil {
				return fail(err)
			}
			replacements[sourcePath] = generatedPath
			manifest.Probes = append(manifest.Probes, result.Probes...)
		}
	}

	overlayPath := filepath.Join(tmpDir, "overlay.json")
	overlayBytes, err := json.Marshal(overlay{Replace: replacements})
	if err != nil {
		return fail(err)
	}
	if err := os.WriteFile(overlayPath, overlayBytes, 0o600); err != nil {
		return fail(err)
	}
	return &preparedBuild{tmpDir: tmpDir, overlay: overlayPath, manifest: manifest, pkg: root, packageCount: len(packages), probeCount: len(manifest.Probes)}, nil
}

// buildID hashes the package and its probes (IDs, positions, variables).
func buildID(manifest compiler.Manifest) string {
	h := sha256.New()
	_ = json.NewEncoder(h).Encode(struct {
		Package string
		Probes  []compiler.Probe
	}{manifest.Package, manifest.Probes})
	return hex.EncodeToString(h.Sum(nil))[:12]
}
