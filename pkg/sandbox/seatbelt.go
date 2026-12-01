// Copyright 2026 SandrPod Contributors
// macOS: Seatbelt, via sandbox-exec.
//
// The profile says the same thing the Linux one does — everything readable but
// the hard-locked paths, the work_dir writable, the system rest of the disk
// read-only — expressed in SBPL, where the rules are applied in order and the
// last match wins:
//
//	(deny default)
//	(allow process*) (allow signal (target same-sandbox)) …   ; run at all
//	(allow file-read*)                                        ; reads, …
//	(deny  file-read* (subpath "<hardlock>"))                 ; … except these
//	(allow file-write* (subpath "<work_dir>") (subpath "/tmp") (subpath "<tmp>"))
//
// Two things to know before trusting it:
//
//   - This is the one part of the feature that could not be exercised where it
//     was written: sandbox-exec refuses to nest (`sandbox_apply: Operation not
//     permitted`) inside an already-sandboxed process, which is what a
//     developer shell under MDM turns out to be. The profile is therefore
//     gated behind an explicit `-os-sandbox=seatbelt` and a startup probe that
//     actually runs a trivial command under it; if the probe fails the agent
//     says so and does not pretend.
//   - `(deny default)` is a blunt instrument: a profile that misses one of the
//     services a toolchain expects makes every command fail in a way that looks
//     like a broken install. The allow list below is the conservative core
//     (process, signals, metadata, reads, writes to the work tree, sysctl and
//     mach lookups); widen it with real workloads, not guesses.
package sandbox

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// Seatbelt wraps commands in sandbox-exec.
type Seatbelt struct {
	// Path is the sandbox-exec binary.
	Path string
}

// Name reports the backend.
func (s *Seatbelt) Name() string { return "seatbelt" }

func (s *Seatbelt) binary() string {
	if s.Path != "" {
		return s.Path
	}
	return "/usr/bin/sandbox-exec"
}

// Available checks that sandbox-exec exists and can install a profile here.
func (s *Seatbelt) Available() error {
	path := s.binary()
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("sandbox-exec not available (%v)", err)
	}
	// The probe is the point: on a machine where Seatbelt is already in force
	// for this process (an MDM-managed shell, an existing agent sandbox),
	// sandbox_apply fails and we must not wrap commands in something that
	// cannot start.
	probe := exec.Command(path, "-p", "(version 1)(allow default)", "/usr/bin/true")
	if out, err := probe.CombinedOutput(); err != nil {
		return fmt.Errorf("sandbox-exec cannot apply a profile here (%v): %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Command rewrites path/args to run under sandbox-exec with the policy.
func (s *Seatbelt) Command(policy Policy, path string, args []string) (string, []string, error) {
	profile, err := BuildSeatbeltProfile(policy)
	if err != nil {
		return "", nil, err
	}
	full := append([]string{"-p", profile, "--", path}, args...)
	return s.binary(), full, nil
}

// BuildSeatbeltProfile renders the SBPL text for a policy. Pure, so the
// profile can be inspected (and tested) on any machine.
func BuildSeatbeltProfile(policy Policy) (string, error) {
	var b strings.Builder
	b.WriteString("(version 1)\n")
	b.WriteString("(deny default)\n")

	// Run at all: a process that cannot fork or signal its own children is not
	// a sandbox, it is a crash.
	b.WriteString("(allow process*)\n")
	// A terminal is a capability, not a file. Without it the shell cannot hand the
	// tty to a job, so zsh's completion system prints
	//   compdef:95: can't set tty pgrp: operation not permitted
	// once per interactive start and Ctrl-C / fg / bg stop working.
	b.WriteString("(allow pseudo-tty)\n")
	// tcsetpgrp is an ioctl, not a read or a write. Without it a login shell cannot
	// claim the terminal, so zsh prints
	//   compdef:95: can't set tty pgrp: operation not permitted
	// at every interactive start and job control (Ctrl-C, fg, bg) does not work.
	b.WriteString("(allow file-ioctl (subpath \"/dev\"))\n")
	b.WriteString("(allow signal (target same-sandbox))\n")
	b.WriteString("(allow file-read-metadata)\n")
	b.WriteString("(allow sysctl-read)\n")
	// Mach lookups are how macOS processes reach launchd and friends; without a
	// broad allow nothing starts. The hardlock set is about files, not IPC.
	b.WriteString("(allow mach-lookup)\n")
	b.WriteString("(allow ipc-posix-shm)\n")

	// Network. Three cases, and the middle one is the interesting one:
	//   - nothing: outbound is allowed (the egress proxy is a filter anyway);
	//   - ProxyOnlyPort: outbound is allowed to that one loopback port, so a
	//     process that ignores the proxy variables has nowhere to go;
	//   - NetworkNone: no outbound at all.
	switch {
	case policy.NetworkNone:
		// nothing
	case policy.ProxyOnlyPort > 0:
		b.WriteString(fmt.Sprintf("(allow network-outbound (remote ip %s))\n",
			sbplString(fmt.Sprintf("localhost:%d", policy.ProxyOnlyPort))))
		// DNS goes through mDNSResponder over a unix socket; without this the
		// narrowing also breaks name resolution, and every failure looks like
		// "the network is down". The operation is (literal …) — that is how
		// Apple's own profiles spell a unix-socket endpoint — and the path must
		// be the resolved one: /var is a symlink to /private/var and Seatbelt
		// matches the real path.
		b.WriteString("(allow network-outbound (literal \"/private/var/run/mDNSResponder\"))\n")
		// A local server (a dev server, a Jupyter kernel) is not egress: let it
		// listen, since the proxy is about where traffic goes.
		b.WriteString("(allow network-bind (local ip \"localhost:*\"))\n")
	default:
		b.WriteString("(allow network-outbound)\n")
	}

	// Reads: everything, then the hard-locked paths taken back. A later rule
	// wins in SBPL, which is why the denies come after the global allow.
	b.WriteString("(allow file-read*)\n")
	deny := expanded(policy.ReadDeny)
	for _, p := range deny {
		if p == "/" {
			continue
		}
		b.WriteString(fmt.Sprintf("(deny file-read* (subpath %s))\n", sbplString(p)))
	}

	// Preference files are readable even when a hardlock covers the directory that
	// holds them, because denying them does not stop anything — it only produces
	// noise. Every process that touches CFPreferences asks the kernel for a sandbox
	// extension on these paths, and a refusal prints, on stderr, once per file:
	//
	//   sandbox_extension_issue_file failed for /Library/Managed Preferences/…:
	//   1 (Operation not permitted)
	//
	// which lands in the output of an ordinary `curl` and looks like a failure of
	// the sandbox. Reading global preferences is not a persistence vector; writing
	// them is, and that stays denied because the write rules are a separate allow
	// list.
	prefs := []string{"/Library/Preferences", "/Library/Managed Preferences"}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		prefs = append(prefs, filepath.Join(home, "Library/Preferences"))
	}
	for _, p := range prefs {
		b.WriteString(fmt.Sprintf("(allow file-read* (subpath %s))\n", sbplString(p)))
	}
	// A daemon asks cfprefsd for preferences over XPC and needs a *sandbox
	// extension* on the files, not just read permission. Without these two rules a
	// launchd-installed agent prints, on stderr of every command that touches
	// preferences (curl does, for proxy settings):
	//
	//   sandbox_extension_issue_file failed for /Library/Managed Preferences/…
	//
	// The scope is the preference roots and cfprefsd only: this is about letting a
	// process read its own session's preferences, not about handing out extensions
	// generally.
	b.WriteString("(allow file-issue-extension (subpath \"/Library/Preferences\"))\n")
	b.WriteString("(allow file-issue-extension (subpath \"/Library/Managed Preferences\"))\n")
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		b.WriteString(fmt.Sprintf("(allow file-issue-extension (subpath %s))\n",
			sbplString(filepath.Join(home, "Library/Preferences"))))
	}
	b.WriteString("(allow mach-lookup (global-name \"com.apple.cfprefsd.daemon\"))\n")
	b.WriteString("(allow mach-lookup (global-name \"com.apple.cfprefsd.agent\"))\n")

	// Writes: the work tree and the temp dirs only. With (deny default) the
	// rest of the disk is already read-only, so no deny pass is needed.
	writable := append([]string{policy.WorkDir}, policy.WriteAllow...)
	// Shell history: rc files set HISTFILE to ~/.zsh_history regardless of the
	// environment we hand them, so without these two the shell warns
	//   zsh: locking failed for /Users/…/.zsh_history: operation not permitted
	// on every start and saves nothing. Two files, named, in the user's own home —
	// not the directory that holds them.
	shellStateRegex := ""
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		// A shell keeps state in files beside its rc files, and rewrites them by
		// writing a sibling temp file and renaming it over the original:
		// `.zsh_history.new` -> `.zsh_history`, `.zcompdump-<host>-<version>`.
		// Allowing only the finished file is not enough — zsh still reports
		//   zsh: locking failed for /Users/…/.zsh_history: operation not permitted
		// because the write it actually performs is to the temp file.
		//
		// One regex, top level of the user's own home, these names only. Not the
		// directory, so everything else stays read-only.
		shellStateRegex = "^" + regexp.QuoteMeta(home) +
			`/(\.zsh_history|\.zcompdump|\.bash_history|\.zsh_sessions)[^/]*$`
	}
	writable = append(writable, "/tmp", "/private/tmp", os.TempDir(), "/dev")
	var rules []string
	for _, dir := range expanded(writable) {
		if dir == "/" || dir == "" {
			continue
		}
		rules = append(rules, fmt.Sprintf("(subpath %s)", sbplString(dir)))
	}
	if len(rules) > 0 {
		b.WriteString("(allow file-write* " + strings.Join(rules, " ") + ")\n")
	}
	if shellStateRegex != "" {
		// SBPL regex syntax is `#"pattern"`: a sharp, then the pattern in quotes.
		// Quoting it with strconv would escape the backslashes and hand SBPL a
		// regex that matches a literal backslash — so the pattern is inserted as
		// it is; it is built from the home directory and fixed names, and contains
		// no quotes.
		if !strings.Contains(shellStateRegex, `"`) {
			b.WriteString(fmt.Sprintf("(allow file-write* (regex #\"%s\"))\n", shellStateRegex))
		}
	}
	// Mandatory-deny paths inside the writable tree: readable (the allow of
	// file-read* stands), not writable. Later rules win, so these come last.
	for _, p := range expanded(policy.WriteDeny) {
		b.WriteString(fmt.Sprintf("(deny file-write* (subpath %s))\n", sbplString(p)))
	}

	// Masked files degrade to a read deny on macOS: there is no mount to
	// substitute under, so the honest fallback is "you cannot read it", which
	// breaks the tool rather than handing it the real value. Applied last so a
	// broader allow above cannot re-open it.
	for _, m := range policy.ReadSubstitute {
		p := m.RealPath
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			p = resolved
		}
		b.WriteString(fmt.Sprintf("(deny file-read* (literal %s))\n", sbplString(p)))
	}
	return b.String(), nil
}

// sbplString quotes a path for an SBPL string literal.
func sbplString(p string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	return `"` + r.Replace(filepath.Clean(p)) + `"`
}

// seatbeltNoise reports whether a stderr line is macOS complaining that it could
// not hand a process a sandbox extension for a preference file.
//
// It is not the program's output: libsystem prints it because the profile refused
// an extension the program never asked for — CFPreferences asks on its behalf the
// moment anything reads a setting. On a launchd-installed agent this lands in the
// stderr of an ordinary `curl`, seven lines of it, and reads like a broken sandbox.
//
// The profile allows what it needs now; this stays as a belt for the cases the
// profile cannot cover (an older profile already in flight, a sandbox created
// before the upgrade), because the alternative is a user reading fifteen words of
// kernel diagnostics before their command's output.
func seatbeltNoise(line string) bool {
	if !strings.HasPrefix(line, "sandbox_extension_issue_file failed for ") {
		return false
	}
	return strings.Contains(line, "/Library/Preferences") ||
		strings.Contains(line, "/Library/Managed Preferences")
}

// StripSeatbeltNoise removes those lines from a block of stderr. Everything else is
// returned unchanged, including other sandbox refusals: those are real.
func StripSeatbeltNoise(stderr string) string {
	if stderr == "" || !strings.Contains(stderr, "sandbox_extension_issue_file failed for ") {
		return stderr
	}
	lines := strings.Split(stderr, "\n")
	out := lines[:0]
	for _, l := range lines {
		if seatbeltNoise(l) {
			continue
		}
		out = append(out, l)
	}
	return strings.Join(out, "\n")
}
