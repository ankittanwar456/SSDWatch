package main

import (
	"fmt"
	"hash/fnv"
	"strings"
)

// interpSpec describes one interpreter's command line well enough to find the
// program it runs. Anything it doesn't recognise makes the result uncertain,
// and uncertain processes are never merged with others.
type interpSpec struct {
	// Single-dash options are whole words (-jar, -File) rather than letter
	// clusters (-uc for python).
	words    bool
	foldCase bool

	value        set      // option takes the next argument
	inline       set      // option means the program is given inline (-c, --eval)
	target       set      // option's value is the program (-jar, -File)
	switches     set      // option takes no value
	selfPrefixes []string // whole-token options carrying their own value: -Xmx4g, -Dk=v

	subcommands set // one may come before the program: deno run, dotnet exec
	inlineSubs  set // subcommands whose program is inline: deno eval

	// First positional argument is a command, not a file (powershell.exe).
	positionalIsCommand bool

	// Windows-style options: /c, /prefetch:1.
	slashFlags bool

	// Letter classes for clustered single-dash options (words == false).
	shortValue       string // takes the rest of the token, or the next argument
	shortOptAttached string // takes only the rest of the token, if any
	shortInline      string
	shortSwitch      string
}

type set map[string]bool

func newSet(items ...string) set {
	s := make(set, len(items))
	for _, it := range items {
		s[it] = true
	}
	return s
}

var nodeSpec = &interpSpec{
	words:  true,
	value:  newSet("-r", "--require", "--import", "--loader", "--experimental-loader", "-C", "--conditions", "--input-type", "--title", "--env-file", "--env-file-if-exists", "--inspect-port"),
	inline: newSet("-e", "--eval", "-p", "--print"),
	switches: newSet("--no-warnings", "--no-deprecation", "--enable-source-maps", "--expose-gc", "--trace-warnings",
		"--trace-deprecation", "--trace-uncaught", "--inspect", "--inspect-brk", "--preserve-symlinks", "--watch",
		"--experimental-vm-modules", "--experimental-strip-types", "--abort-on-uncaught-exception", "-c", "--check", "-i", "--interactive"),
}

var bunSpec = &interpSpec{
	words:       true,
	value:       newSet("-r", "--preload", "--cwd", "-c", "--config", "--env-file"),
	inline:      newSet("-e", "--eval", "-p", "--print"),
	switches:    newSet("--watch", "--hot", "--smol", "--bun", "--silent"),
	subcommands: newSet("run", "x", "test"),
}

var denoSpec = &interpSpec{
	words:        true,
	value:        newSet("-c", "--config", "--import-map", "--lock", "--cert", "--location", "--env-file"),
	switches:     newSet("-A", "--allow-all", "-q", "--quiet", "--watch", "--no-check", "--no-prompt", "--cached-only"),
	selfPrefixes: []string{"--allow-", "--deny-", "--unstable", "--v8-flags="},
	subcommands:  newSet("run", "test", "serve", "bench"),
	inlineSubs:   newSet("eval", "repl", "task"),
}

var pythonSpec = &interpSpec{
	value:            newSet("--check-hash-based-pycs"),
	switches:         newSet("--help", "--version", "--help-env", "--help-xoptions", "--help-all"),
	shortValue:       "WX",
	shortInline:      "cm",
	shortSwitch:      "bBdEhiIOPqRsSuvVx",
	shortOptAttached: "",
}

var rubySpec = &interpSpec{
	value:            newSet("--encoding", "--external-encoding", "--internal-encoding", "--enable", "--disable"),
	switches:         newSet("--verbose", "--version", "--copyright", "--disable-gems", "--jit", "--yjit", "--backtrace-limit"),
	shortValue:       "ICEFr",
	shortOptAttached: "Wx0TK",
	shortInline:      "e",
	shortSwitch:      "acdhlnpsSvwy",
}

var perlSpec = &interpSpec{
	shortValue:       "IMm",
	shortOptAttached: "xl0iCd",
	shortInline:      "eE",
	shortSwitch:      "acfnpstTuUvwWX",
}

// -s and -i read the program from stdin or the terminal.
var shellSpec = &interpSpec{
	value:       newSet("--rcfile", "--init-file"),
	inline:      newSet("--interactive"),
	switches:    newSet("--login", "--norc", "--noprofile", "--posix", "--noediting", "--restricted"),
	shortValue:  "oO",
	shortInline: "csi",
	shortSwitch: "abefhklmnprtuvxBCEHPT",
}

var javaSpec = &interpSpec{
	words:  true,
	value:  newSet("-cp", "-classpath", "--class-path", "-p", "--module-path", "--upgrade-module-path", "--add-modules", "--limit-modules", "--add-opens", "--add-exports", "--add-reads", "--source"),
	inline: newSet("-m", "--module"),
	target: newSet("-jar"),
	switches: newSet("-server", "-client", "-version", "-showversion", "--show-version", "-ea", "-da", "-esa", "-dsa",
		"-enableassertions", "-disableassertions", "-enablesystemassertions", "-disablesystemassertions", "--enable-preview"),
	selfPrefixes: []string{"-X", "-D", "-ea:", "-da:", "-verbose", "-agentlib:", "-agentpath:", "-javaagent:", "-splash:", "--add-opens=", "--add-exports="},
}

var dotnetSpec = &interpSpec{
	words:       true,
	value:       newSet("--depsfile", "--runtimeconfig", "--additionalprobingpath", "--additional-deps", "--fx-version", "--roll-forward"),
	subcommands: newSet("exec"),
}

var pwshSpec = &interpSpec{
	words:    true,
	foldCase: true,
	value: newSet("-executionpolicy", "-ep", "-ex", "-workingdirectory", "-wd", "-configurationname", "-config",
		"-inputformat", "-inp", "-if", "-outputformat", "-o", "-of", "-settingsfile", "-settings", "-windowstyle", "-w",
		"-custompipename", "-version", "-v"),
	inline:   newSet("-command", "-c", "-encodedcommand", "-ec", "-e", "-commandwithargs", "-cwa"),
	target:   newSet("-file", "-f"),
	switches: newSet("-noprofile", "-nop", "-nologo", "-noninteractive", "-noni", "-noexit", "-noe", "-sta", "-mta", "-login", "-l"),
}

var windowsPowerShellSpec = func() *interpSpec {
	spec := *pwshSpec
	spec.positionalIsCommand = true
	return &spec
}()

// The stock Electron runtime runs whichever app folder it is given; packaged
// apps rename their binary and bundle, so they are judged as apps instead.
var electronSpec = &interpSpec{
	words:    true,
	switches: newSet("--no-sandbox", "--disable-gpu", "--enable-logging", "--inspect", "--inspect-brk"),
}

// cmd /c runs the program that follows.
var cmdSpec = &interpSpec{
	words:      true,
	foldCase:   true,
	slashFlags: true,
	switches:   newSet("/c", "/k", "/s", "/q", "/d", "/a", "/u", "/r"),
}

// genericSpec applies to every other program: switches alone (an app's
// helpers) keep it one app, while a program or file argument becomes part of
// its identity, since any executable might be a host for something else.
var genericSpec = &interpSpec{words: true}

var genericWindowsSpec = &interpSpec{words: true, slashFlags: true}

// Keyed by normalizeInterpreter's result.
var interpreterSpecs = map[string]*interpSpec{
	"node": nodeSpec, "bun": bunSpec, "deno": denoSpec,
	"python": pythonSpec, "pythonw": pythonSpec, "ruby": rubySpec, "perl": perlSpec,
	"sh": shellSpec, "bash": shellSpec, "zsh": shellSpec, "dash": shellSpec,
	"java": javaSpec, "javaw": javaSpec, "dotnet": dotnetSpec,
	"pwsh": pwshSpec, "powershell": windowsPowerShellSpec,
	"electron": electronSpec, "cmd": cmdSpec,
}

const genericRuntimeBundle = "electron"

// normalizeInterpreter maps python3.13t.exe, python_d.exe, python3.12-dbg,
// node.exe to their base name.
func normalizeInterpreter(name string) string {
	n := strings.TrimSuffix(strings.ToLower(name), ".exe")
	n = strings.TrimSuffix(strings.TrimSuffix(n, "_d"), "-dbg") // CPython debug builds
	if len(n) > 1 && n[len(n)-1] == 't' && n[len(n)-2] >= '0' && n[len(n)-2] <= '9' {
		n = n[:len(n)-1] // free-threaded CPython builds
	}
	return strings.TrimRight(n, "0123456789.")
}

const maxKeyBytes = 512

// groupIdentity decides which processes are judged as one app. App bundles
// fold their helpers together. Otherwise a program's first positional
// argument (an interpreter's script, a host's target) is part of its
// identity: processes merge only when it is certainly the same fully
// qualified path with the same arguments after it. Anything less certain
// returns perProcess, and the caller keeps that process on its own.
func groupIdentity(path string, args []string) (key, name string, perProcess bool) {
	exe := baseName(path)
	spec := interpreterSpecs[normalizeInterpreter(exe)]
	// The bundle directly holding the executable decides: Python.app or
	// Electron.app are runtimes, while Code.app/Contents/MacOS/Electron is
	// VS Code's own binary and belongs with its helpers.
	normalized := strings.ReplaceAll(path, "\\", "/")
	if idx := strings.LastIndex(normalized, ".app/"); idx >= 0 {
		if interpreterSpecs[normalizeInterpreter(baseName(normalized[:idx]))] == nil {
			spec = nil
		}
	}
	if spec == nil {
		return appIdentity(path, args)
	}
	return interpreterIdentity(spec, path, args)
}

func interpreterIdentity(spec *interpSpec, path string, args []string) (key, name string, perProcess bool) {
	exe := baseName(path)
	name = exe
	// process.title and similar rewrite argv; then the program is unknown.
	if len(args) < 2 || normalizeInterpreter(baseName(strings.TrimPrefix(args[0], "-"))) != normalizeInterpreter(exe) {
		return path, name, true
	}
	target, at, certain := spec.program(args)
	if target != "" {
		name += " " + baseName(target)
	}
	if !certain || !isFullyQualified(target, isWindowsPath(path)) || isProcessLocalPath(target) {
		return path, name, true
	}
	return targetKey(path, args[at:]), name, false
}

func targetKey(path string, fromTarget []string) string {
	key := path + "\x00" + strings.Join(fromTarget, "\x00")
	if len(key) > maxKeyBytes {
		h := fnv.New64a()
		h.Write([]byte(key))
		key = fmt.Sprintf("%s#%016x", path, h.Sum64())
	}
	return key
}

func appIdentity(path string, args []string) (key, name string, perProcess bool) {
	normalized := strings.ReplaceAll(path, "\\", "/")
	if end := owningBundleEnd(normalized); end > 0 {
		bundle := baseName(normalized[:end-len(".app")])
		// Helpers of the stock runtime can belong to any app it was pointed at.
		return path[:end], bundle, strings.EqualFold(bundle, genericRuntimeBundle)
	}
	name = baseName(path)
	if len(args) > 0 && args[0] != "" {
		name = baseName(strings.TrimPrefix(args[0], "-"))
	}
	if path == "" {
		return name, name, true
	}
	windows := isWindowsPath(path)
	spec := genericSpec
	if windows {
		spec = genericWindowsSpec
	}
	target, at, certain := spec.program(args)
	switch {
	case target == "" && certain:
		return path, name, false
	case target == "" || !certain || !isFullyQualified(target, windows) || isProcessLocalPath(target):
		return path, name, true
	}
	return targetKey(path, args[at:]), name + " " + baseName(target), false
}

// owningBundleEnd returns where the bundle that owns path ends. Helpers
// nested elsewhere fold into the outer app, but apps shipped in an app's
// Contents/Applications (Instruments inside Xcode) are apps of their own.
func owningBundleEnd(path string) int {
	idx := strings.Index(path, ".app/")
	if idx < 0 {
		return 0
	}
	end := idx + len(".app")
	const nestedApps = "/Contents/Applications/"
	for strings.HasPrefix(path[end:], nestedApps) {
		next := strings.Index(path[end+len(nestedApps):], ".app/")
		if next < 0 {
			break
		}
		end = end + len(nestedApps) + next + len(".app")
	}
	return end
}

// program finds what the interpreter runs and its index in args. certain is
// false when the program is inline code or an unrecognised option directly
// before it might have taken it as a value.
func (s *interpSpec) program(args []string) (target string, at int, certain bool) {
	unknownBefore := false
	usedSubcommand := false
	for i := 1; i < len(args); i++ {
		arg := args[i]
		tok := arg
		if s.foldCase {
			tok = strings.ToLower(arg)
		}
		switch {
		case arg == "--":
			if i+1 < len(args) {
				return args[i+1], i + 1, !s.positionalIsCommand
			}
			return "", 0, false
		case arg == "" || arg == "-":
			if arg == "-" {
				return "", 0, false // program read from stdin
			}
		case s.slashFlags && len(arg) > 1 && arg[0] == '/' && !strings.ContainsAny(arg[1:], `/\`):
			opt, _, hasValue := strings.Cut(tok, ":")
			unknownBefore = !hasValue && !s.switches[opt]
		case strings.HasPrefix(arg, "-") && (s.words || strings.HasPrefix(arg, "--")):
			opt, value, hasValue := strings.Cut(tok, "=")
			switch {
			case s.inline[opt]:
				return "", 0, false
			case s.target[opt]:
				if hasValue {
					return arg[len(opt)+1:], i, true
				}
				if i+1 < len(args) {
					return args[i+1], i + 1, true
				}
				return "", 0, false
			case s.value[opt]:
				if !hasValue {
					i++
				}
				unknownBefore = false
			case hasValue && value != "", s.switches[opt], hasAnyPrefix(arg, s.selfPrefixes):
				unknownBefore = false
			default:
				unknownBefore = true
			}
		case strings.HasPrefix(arg, "-"):
			consumed, ok, unknown := s.cluster(arg[1:])
			if !ok {
				return "", 0, false
			}
			if consumed {
				i++
			}
			unknownBefore = unknown
		case !usedSubcommand && s.inlineSubs[arg]:
			return "", 0, false
		case !usedSubcommand && s.subcommands[arg]:
			usedSubcommand = true
		default:
			if s.positionalIsCommand {
				return arg, i, false
			}
			return arg, i, !unknownBefore
		}
	}
	return "", 0, true // no program argument; the caller decides what that means
}

// cluster parses getopt-style letters such as -uOc. It reports whether the
// next argument was consumed as a value, ok=false for inline code, and
// unknown when a letter it doesn't recognise might take the next argument.
func (s *interpSpec) cluster(letters string) (consumedNext, ok, unknown bool) {
	for j := 0; j < len(letters); j++ {
		c := letters[j]
		switch {
		case strings.IndexByte(s.shortInline, c) >= 0:
			return false, false, false
		case strings.IndexByte(s.shortValue, c) >= 0:
			return j == len(letters)-1, true, false
		case strings.IndexByte(s.shortOptAttached, c) >= 0:
			return false, true, false
		case strings.IndexByte(s.shortSwitch, c) >= 0:
		default:
			return false, true, true
		}
	}
	return false, true, false
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func isWindowsPath(p string) bool {
	return strings.Contains(p, "\\") || (len(p) >= 2 && p[1] == ':')
}

// isFullyQualified rejects paths that depend on the process's current
// directory or, on Windows, its current drive (\app\x.js, C:x.js).
func isFullyQualified(p string, windows bool) bool {
	if !windows {
		return strings.HasPrefix(p, "/")
	}
	if strings.HasPrefix(p, `\\`) || strings.HasPrefix(p, "//") {
		return len(p) > 2 && p[2] != '\\' && p[2] != '/'
	}
	return len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/') &&
		((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z'))
}

// isProcessLocalPath catches paths that name a different file in every
// process: stdin, inherited descriptors, Windows device namespaces and pipes.
func isProcessLocalPath(p string) bool {
	unix := strings.ToLower(p)
	if strings.HasPrefix(unix, "/dev/") || strings.HasPrefix(unix, "/proc/") {
		return true
	}
	win := strings.ReplaceAll(unix, "/", `\`)
	return strings.HasPrefix(win, `\\.\`) || strings.HasPrefix(win, `\\?\pipe\`) || strings.HasPrefix(win, `\\?\globalroot\`)
}

func processScopedKey(key string, pid int32, start uint64) string {
	return fmt.Sprintf("%s\x00pid %d@%d", key, pid, start)
}

var genericScripts = newSet("index", "main", "cli", "app", "server", "start", "run", "bin", "__main__", "entry")

var genericFolders = newSet("dist", "build", "lib", "src", "bin", "out", "cli", "app", "server", "node_modules", ".bin")

// programLabel names a program for people where its file name says little.
// Groups keep their own name, because ignore lists match on it.
func programLabel(path string, args []string, group string) string {
	if strings.HasPrefix(baseName(path), "qemu-system-") && strings.Contains(path, "/emulator/") {
		return "Android Emulator"
	}
	for _, arg := range args {
		if arg == "org.gradle.launcher.daemon.bootstrap.GradleDaemon" {
			return "Gradle (builds)"
		}
	}
	exe := baseName(path)
	spec := interpreterSpecs[normalizeInterpreter(exe)]
	if spec == nil || len(args) < 2 || owningBundleEnd(path) > 0 {
		return group
	}
	target, _, certain := spec.program(args)
	if !certain || !strings.HasPrefix(target, "/") {
		return group
	}
	parts := strings.Split(strings.Trim(target, "/"), "/")
	script, _, _ := strings.Cut(parts[len(parts)-1], ".")
	if !genericScripts[script] {
		return group
	}
	for i := len(parts) - 2; i >= 0; i-- {
		if !genericFolders[parts[i]] {
			return parts[i] + " (" + exe + ")"
		}
	}
	return group
}
