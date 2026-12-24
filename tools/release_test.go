//go:build !integration && !e2e

package tools_test

import (
	"context"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type releaseFixture struct{ repo, remote, source, initialRefs string }

func newReleaseFixture(t *testing.T) releaseFixture {
	t.Helper()
	base := t.TempDir()
	repo := filepath.Join(base, "caller")
	remote := filepath.Join(base, "remote.git")
	mustRun(t, base, nil, "git", "init", "--bare", "--quiet", remote)
	mustRun(t, base, nil, "git", "init", "--quiet", "-b", "main", repo)
	for _, pair := range [][2]string{{"user.name", "Fixture"}, {"user.email", "fixture@example.invalid"}, {"commit.gpgsign", "false"}, {"tag.gpgsign", "false"}} {
		mustRun(t, repo, nil, "git", "config", pair[0], pair[1])
	}
	mustRun(t, repo, nil, "git", "remote", "add", "origin", remote)
	write(t, filepath.Join(repo, "scripts/release.sh"), read(t, filepath.Join(rootDir(t), "scripts/release.sh")))
	write(t, filepath.Join(repo, "scripts/candidate.py"), read(t, filepath.Join(rootDir(t), "scripts/candidate.py")))
	write(t, filepath.Join(repo, "docs/releases/v0.9.0/NOTICE.md"), []byte("# v0.9.0"))
	write(t, filepath.Join(repo, "docs/releases/v0.5.0/NOTICE.md"), []byte("# v0.5.0"))
	write(t, filepath.Join(repo, "go.mod"), []byte("module example.invalid/fixture\n\ngo 1.27.5\n"))
	write(t, filepath.Join(repo, "fixture.go"), []byte("package fixture\n"))
	write(
		t,
		filepath.Join(repo, "packages/test/go.mod"),
		[]byte(
			"module example.invalid/fixture/packages/test\n\ngo 1.27.5\n\nrequire example.invalid/fixture v0.0.0\n\nreplace example.invalid/fixture => ../..\n",
		),
	)
	write(
		t,
		filepath.Join(repo, "packages/test/adapter.go"),
		[]byte("package adapter\nimport _ \"example.invalid/fixture\"\n"),
	)
	write(
		t,
		filepath.Join(repo, "Makefile"),
		[]byte(`lint test test-integration test-e2e test-live vuln cover fuzz bench:
	@test ! -f reject-check
modules:
	@printf '.\npackages/test\n'
`),
	)
	mustRun(t, repo, nil, "git", "add", ".")
	mustRun(t, repo, nil, "git", "commit", "--no-gpg-sign", "--quiet", "-m", "fixture")
	mustRun(t, repo, nil, "git", "push", "--no-signed", "origin", "main")
	initialRefs := mustRun(t, repo, nil, "git", "ls-remote", "--refs", remote)
	write(t, filepath.Join(repo, "source.txt"), []byte("unpublished source\n"))
	mustRun(t, repo, nil, "git", "add", "source.txt")
	mustRun(t, repo, nil, "git", "commit", "--no-gpg-sign", "--quiet", "-m", "source")
	source := mustRun(t, repo, nil, "git", "rev-parse", "HEAD")
	return releaseFixture{repo: repo, remote: remote, source: source, initialRefs: initialRefs}
}

func (f releaseFixture) invoke(t *testing.T, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/bash", append([]string{"scripts/release.sh"}, args...)...)
	isolateProcess(cmd)
	cmd.Dir = f.repo
	cmd.Env = append(os.Environ(), "GOWORK=off", "GONOSUMDB=example.invalid/*")
	answer := "y"
	if args[0] == "decline" {
		cmd.Args = append(cmd.Args[:2], args[1:]...)
		answer = "n"
	}
	cmd.Stdin = strings.NewReader(answer + "\n")
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestReleasePreservesCallerAndPublishesExactRefs(t *testing.T) {
	// Arrange: unrelated local tag and private untracked contents.
	f := newReleaseFixture(t)
	mustRun(t, f.repo, nil, "git", "tag", "unrelated")
	write(t, filepath.Join(f.repo, "private.txt"), []byte("private"))
	before := f.snapshot(t)
	// Act.
	out, err := f.invoke(t, "patch", f.source)
	// Assert.
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := mustRun(t, f.repo, nil, "git", "rev-parse", "HEAD"); got != f.source {
		t.Fatal("caller HEAD changed")
	}
	if got := f.snapshot(t); got != before {
		t.Fatal("caller contents changed")
	}
	refs := mustRun(t, f.repo, nil, "git", "ls-remote", "--refs", f.remote)
	if !strings.Contains(refs, "refs/tags/v0.0.1") || strings.Contains(refs, "unrelated") {
		t.Fatalf("wrong refs %s", refs)
	}
	for _, op := range []string{"inspect", "resume", "finish"} {
		if out, err := f.invoke(t, op); err != nil {
			t.Fatalf("%s: %v\n%s", op, err, out)
		}
	}
}

func TestReleaseRejectsDirtySourceAndFailedGate(t *testing.T) {
	for _, mode := range []string{"dirty", "staged", "gate"} {
		t.Run(mode, func(t *testing.T) {
			// Arrange.
			f := newReleaseFixture(t)
			if mode == "gate" {
				write(t, filepath.Join(f.repo, "reject-check"), []byte("fail"))
				mustRun(t, f.repo, nil, "git", "add", "reject-check")
				mustRun(t, f.repo, nil, "git", "commit", "--no-gpg-sign", "--quiet", "-m", "reject gate")
				f.source = mustRun(t, f.repo, nil, "git", "rev-parse", "HEAD")
			} else {
				write(t, filepath.Join(f.repo, "fixture.go"), []byte("package changed\n"))
				if mode == "staged" {
					mustRun(t, f.repo, nil, "git", "add", "fixture.go")
				}
			}
			// Act.
			out, err := f.invoke(t, "patch", f.source)
			// Assert.
			if err == nil {
				t.Fatalf("unexpected success: %s", out)
			}
			if refs := mustRun(t, f.repo, nil, "git", "ls-remote", "--refs", f.remote); refs != f.initialRefs {
				t.Fatalf("gate published %s", refs)
			}
		})
	}
}

func TestReleaseRecoveryAfterRejectedPush(t *testing.T) {
	// Arrange: actual remote rejecting hook.
	f := newReleaseFixture(t)
	hook := filepath.Join(f.remote, "hooks/pre-receive")
	write(t, hook, []byte("#!/bin/sh\nexit 1\n"))
	if err := os.Chmod(hook, 0700); err != nil {
		t.Fatal(err)
	}
	// Act: failure keeps immutable candidate; subsequent retry publishes that same object.
	out, err := f.invoke(t, "patch", f.source)
	if err == nil {
		t.Fatalf("rejected push succeeded: %s", out)
	}
	record := filepath.Join(f.repo, ".git/library-releases/active")
	candidate := string(read(t, filepath.Join(record, "candidate")))
	if err = os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	if out, err = f.invoke(t, "resume"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	// Assert.
	if string(read(t, filepath.Join(record, "candidate"))) != candidate {
		t.Fatal("retry replaced candidate")
	}
	if !strings.Contains(
		mustRun(t, f.repo, nil, "git", "ls-remote", "--refs", f.remote),
		strings.TrimSpace(candidate),
	) {
		t.Fatal("wrong published object")
	}
}

func TestReleaseRejectsChangedCandidateAndUnknownOutcome(t *testing.T) {
	for _, mode := range []string{"candidate", "unknown", "destination", "collision"} {
		t.Run(mode, func(t *testing.T) {
			// Arrange: retain a candidate after rejecting publication.
			f := newReleaseFixture(t)
			hook := filepath.Join(f.remote, "hooks/pre-receive")
			write(t, hook, []byte("#!/bin/sh\nexit 1\n"))
			if err := os.Chmod(hook, 0700); err != nil {
				t.Fatal(err)
			}
			if out, err := f.invoke(t, "patch", f.source); err == nil {
				t.Fatalf("expected rejection: %s", out)
			}
			record := filepath.Join(f.repo, ".git/library-releases/active")
			switch mode {
			case "candidate":
				write(t, filepath.Join(record, "checkout/fixture.go"), []byte("package changed\n"))
			case "unknown":
				write(t, filepath.Join(record, "status"), []byte("unknown\n"))
			case "destination":
				mustRun(t, f.repo, nil, "git", "remote", "set-url", "origin", f.remote+"-other")
			case "collision":
				write(t, filepath.Join(record, "refs"), []byte("refs/tags/v0.0.1 "+strings.Repeat("0", 40)+"\n"))
			}
			// Act / Assert.
			if out, err := f.invoke(t, "resume"); err == nil {
				t.Fatalf("unsafe resume: %s", out)
			}
		})
	}
}

func TestReleaseChecksSelectedSource(t *testing.T) {
	// Arrange: current HEAD differs from the explicitly selected, failing source.
	f := newReleaseFixture(t)
	write(t, filepath.Join(f.repo, "reject-check"), []byte("failure"))
	mustRun(t, f.repo, nil, "git", "add", "reject-check")
	mustRun(t, f.repo, nil, "git", "commit", "--no-gpg-sign", "--quiet", "-m", "failing source")
	selected := mustRun(t, f.repo, nil, "git", "rev-parse", "HEAD")
	mustRun(t, f.repo, nil, "git", "rm", "reject-check")
	mustRun(t, f.repo, nil, "git", "commit", "--no-gpg-sign", "--quiet", "-m", "passing head")
	// Act.
	out, err := f.invoke(t, "patch", selected)
	// Assert: checking only the current passing HEAD would incorrectly publish.
	if err == nil {
		t.Fatalf("unverified source published: %s", out)
	}
	if refs := mustRun(t, f.repo, nil, "git", "ls-remote", "--refs", f.remote); refs != f.initialRefs {
		t.Fatal(refs)
	}
}

func TestReleaseRequiresAtomicPush(t *testing.T) {
	// Arrange: server does not advertise the required atomic capability.
	f := newReleaseFixture(t)
	mustRun(t, f.repo, nil, "git", "--git-dir="+f.remote, "config", "receive.advertiseAtomic", "false")
	// Act.
	out, err := f.invoke(t, "patch", f.source)
	// Assert: no silent fallback to non-atomic publication.
	if err == nil {
		t.Fatalf("non-atomic release succeeded: %s", out)
	}
	if refs := mustRun(t, f.repo, nil, "git", "ls-remote", "--refs", f.remote); refs != f.initialRefs {
		t.Fatal(refs)
	}
}

func TestReleaseUnknownRequiresSuccessfulInspection(t *testing.T) {
	// Arrange: prepared candidate after server rejection.
	f := newReleaseFixture(t)
	hook := filepath.Join(f.remote, "hooks/pre-receive")
	write(t, hook, []byte("#!/bin/sh\nexit 1\n"))
	if err := os.Chmod(hook, 0700); err != nil {
		t.Fatal(err)
	}
	if out, err := f.invoke(t, "patch", f.source); err == nil {
		t.Fatal(out)
	}
	moved := f.remote + "-offline"
	if err := os.Rename(f.remote, moved); err != nil {
		t.Fatal(err)
	}
	// Act: unavailable remote observation records unknown.
	if out, err := f.invoke(t, "inspect"); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	record := filepath.Join(f.repo, ".git/library-releases/active")
	if strings.TrimSpace(string(read(t, filepath.Join(record, "status")))) != "unknown" {
		t.Fatal("unknown not retained")
	}
	if err := os.Rename(moved, f.remote); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	// Assert: resume remains blocked until inspect resolves uncertainty.
	if out, err := f.invoke(t, "resume"); err == nil {
		t.Fatalf("unknown resume succeeded: %s", out)
	}
	if out, err := f.invoke(t, "inspect"); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if out, err := f.invoke(t, "resume"); err != nil {
		t.Fatalf("%v %s", err, out)
	}
}

func TestReleaseRetainsInterruptedCandidate(t *testing.T) {
	// Arrange: emulate interruption after candidate/ref creation, before phase bookkeeping.
	f := newReleaseFixture(t)
	hook := filepath.Join(f.remote, "hooks/pre-receive")
	write(t, hook, []byte("#!/bin/sh\nexit 1\n"))
	if err := os.Chmod(hook, 0700); err != nil {
		t.Fatal(err)
	}
	if out, err := f.invoke(t, "patch", f.source); err == nil {
		t.Fatal(out)
	}
	record := filepath.Join(f.repo, ".git/library-releases/active")
	candidate := string(read(t, filepath.Join(record, "candidate")))
	write(t, filepath.Join(record, "phase"), []byte("preparing\n"))
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	// Act.
	out, err := f.invoke(t, "resume")
	// Assert.
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if string(read(t, filepath.Join(record, "candidate"))) != candidate {
		t.Fatal("candidate replaced after interruption")
	}
}

func TestReleaseRejectsExistingTags(t *testing.T) {
	for _, location := range []string{"local", "remote", "remote-parent", "local-child"} {
		t.Run(location, func(t *testing.T) {
			// Arrange: an annotated tag already reserves the next adapter version.
			f := newReleaseFixture(t)
			tag := "packages/test/v0.0.1"
			if location == "remote-parent" {
				tag = "packages/test"
			}
			if location == "local-child" {
				tag += "/reserved"
			}
			mustRun(t, f.repo, nil, "git", "tag", "-a", tag, "-m", "reserved")
			if strings.HasPrefix(location, "remote") {
				mustRun(t, f.repo, nil, "git", "push", "--no-signed", "origin", "refs/tags/"+tag)
				mustRun(t, f.repo, nil, "git", "tag", "-d", tag)
			}
			before := mustRun(t, f.repo, nil, "git", "ls-remote", "--refs", f.remote)
			// Act.
			out, err := f.invoke(t, "patch", f.source)
			// Assert: no overwritten tag and no partial root publication.
			if err == nil || !strings.Contains(out, "tag collision") {
				t.Fatalf("collision accepted: %v %s", err, out)
			}
			if _, statErr := os.Lstat(filepath.Join(f.repo, ".git/library-releases/active")); !os.IsNotExist(statErr) {
				t.Fatal("collision left active")
			}
			if got := mustRun(t, f.repo, nil, "git", "ls-remote", "--refs", f.remote); got != before {
				t.Fatal("remote changed after collision")
			}
		})
	}
}

func TestReleaseObservesSuccessfulPushDespiteTransportError(t *testing.T) {
	// Arrange: transport reports failure after the real atomic push has completed.
	f := newReleaseFixture(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	shim := filepath.Join(bin, "git")
	write(t, shim, []byte(`#!/bin/bash
case " $* " in
*' push --atomic '*)
  "$REAL_GIT" -c commit.gpgSign=false -c tag.gpgSign=false -c push.gpgSign=false -C "$CANDIDATE_TREE" update-ref refs/tags/v0.0.1 HEAD^ || exit 76
  "$REAL_GIT" "$@"
  exit 75 ;;
*) exec "$REAL_GIT" "$@" ;;
esac
`))
	if err = os.Chmod(shim, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CANDIDATE_TREE", filepath.Join(f.repo, ".git/library-releases/active/checkout"))
	t.Setenv("REAL_GIT", realGit)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	// Act.
	out, err := f.invoke(t, "patch", f.source)
	// Assert: exact remote identities resolve ambiguity, without a second candidate.
	if err != nil || !strings.Contains(out, "Published and verified") {
		t.Fatalf("publication was not observed: %v %s", err, out)
	}
	for _, op := range []string{"inspect", "resume", "finish"} {
		if out, err := f.invoke(t, op); err != nil {
			t.Fatalf("%s after delivery: %v %s", op, err, out)
		}
	}
}

func TestReleaseBreakVersionPolicy(t *testing.T) {
	for _, baseline := range []string{"v0.8.1", "v1.2.3"} {
		t.Run(baseline, func(t *testing.T) {
			// Arrange: version selection must use the destination's root tags.
			f := newReleaseFixture(t)
			mustRun(t, f.repo, nil, "git", "tag", baseline)
			mustRun(t, f.repo, nil, "git", "push", "--no-signed", "origin", "refs/tags/"+baseline)
			before := mustRun(t, f.repo, nil, "git", "ls-remote", "--refs", f.remote)
			// Act.
			out, err := f.invoke(t, "break", f.source)
			// Assert.
			refs := mustRun(t, f.repo, nil, "git", "ls-remote", "--refs", f.remote)
			if baseline == "v1.2.3" {
				if err == nil || !strings.Contains(out, "import-version migration") || refs != before {
					t.Fatalf("unprepared major migration: %v %s", err, out)
				}
			} else if err != nil || !strings.Contains(refs, "refs/tags/packages/test/v0.9.0") {
				t.Fatalf("incorrect v0 break: %v %s", err, out)
			}
		})
	}
}

func TestReleasePublishesSourceAndPreparedManifests(t *testing.T) {
	// Arrange: release an older ancestor while the caller remains ahead.
	f := newReleaseFixture(t)
	write(t, filepath.Join(f.repo, "later.txt"), []byte("later\n"))
	mustRun(t, f.repo, nil, "git", "add", "later.txt")
	mustRun(t, f.repo, nil, "git", "commit", "--no-gpg-sign", "--quiet", "-m", "later")
	head := mustRun(t, f.repo, nil, "git", "rev-parse", "HEAD")
	// Act.
	out, err := f.invoke(t, "patch", f.source)
	// Assert.
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if got := mustRun(t, f.repo, nil, "git", "--git-dir="+f.remote, "rev-parse", "main"); got != f.source {
		t.Fatalf("main = %s, want source %s", got, f.source)
	}
	if got := mustRun(t, f.repo, nil, "git", "rev-parse", "HEAD"); got != head {
		t.Fatal("local main moved")
	}
	changed := mustRun(t, f.repo, nil, "git", "--git-dir="+f.remote, "diff", "--name-only", "main", "v0.0.1")
	if !strings.Contains(changed, "packages/test/go.sum") {
		t.Fatalf("missing internal dependency checksums: %s", changed)
	}
	sourceMod := mustRun(t, f.repo, nil, "git", "--git-dir="+f.remote, "show", "main:packages/test/go.mod")
	candidateMod := mustRun(t, f.repo, nil, "git", "--git-dir="+f.remote, "show", "v0.0.1:packages/test/go.mod")
	if !strings.Contains(sourceMod, "replace") || strings.Contains(candidateMod, "replace") ||
		!strings.Contains(candidateMod, "v0.0.1") {
		t.Fatalf("source/candidate manifests: %s / %s", sourceMod, candidateMod)
	}
}

func TestReleaseRejectsInvalidMain(t *testing.T) {
	for _, mode := range []string{"detached", "feature", "foreign-source", "diverged", "missing-remote-main", "legacy-record", "previous-format"} {
		t.Run(mode, func(t *testing.T) {
			// Arrange.
			f := newReleaseFixture(t)
			switch mode {
			case "detached":
				mustRun(t, f.repo, nil, "git", "checkout", "--detach")
			case "feature":
				mustRun(t, f.repo, nil, "git", "checkout", "-b", "feature")
			case "foreign-source":
				mustRun(t, f.repo, nil, "git", "checkout", "-b", "feature")
				mustRun(t, f.repo, nil, "git", "commit", "--no-gpg-sign", "--allow-empty", "-m", "foreign")
				f.source = mustRun(t, f.repo, nil, "git", "rev-parse", "HEAD")
				mustRun(t, f.repo, nil, "git", "checkout", "main")
			case "diverged":
				mustRun(t, f.repo, nil, "git", "checkout", "-b", "remote-change", "HEAD^")
				mustRun(t, f.repo, nil, "git", "commit", "--no-gpg-sign", "--allow-empty", "-m", "remote")
				mustRun(t, f.repo, nil, "git", "push", "--no-signed", "origin", "HEAD:main")
				mustRun(t, f.repo, nil, "git", "checkout", "main")
			case "missing-remote-main":
				mustRun(t, f.repo, nil, "git", "--git-dir="+f.remote, "update-ref", "-d", "refs/heads/main")
			case "previous-format":
				write(t, filepath.Join(f.repo, ".git/library-releases/active/format"), []byte("2\n"))
			case "legacy-record":
				if err := os.MkdirAll(filepath.Join(f.repo, ".git/ragy-releases/shell-active"), 0755); err != nil {
					t.Fatal(err)
				}
			}
			before := mustRun(t, f.repo, nil, "git", "ls-remote", "--refs", f.remote)
			// Act.
			out, err := f.invoke(t, "patch", f.source)
			// Assert.
			if err == nil {
				t.Fatalf("unsafe release: %s", out)
			}
			if got := mustRun(t, f.repo, nil, "git", "ls-remote", "--refs", f.remote); got != before {
				t.Fatal("remote changed")
			}
		})
	}
}

func TestReleaseRecoveryAfterMainAdvances(t *testing.T) {
	// Arrange: complete a publication, then move remote main forward.
	f := newReleaseFixture(t)
	if out, err := f.invoke(t, "patch", f.source); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	record := filepath.Join(f.repo, ".git/library-releases/active")
	candidate := string(read(t, filepath.Join(record, "candidate")))
	mustRun(t, f.repo, nil, "git", "commit", "--no-gpg-sign", "--allow-empty", "-m", "next work")
	mustRun(t, f.repo, nil, "git", "push", "--no-signed", "origin", "main")
	before := mustRun(t, f.repo, nil, "git", "ls-remote", "--refs", f.remote)
	// Act.
	out, err := f.invoke(t, "resume")
	// Assert: ancestry proves source delivery; recovery must never rewind main.
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if got := mustRun(t, f.repo, nil, "git", "ls-remote", "--refs", f.remote); got != before {
		t.Fatal("recovery changed refs")
	}
	if got := string(read(t, filepath.Join(record, "candidate"))); got != candidate {
		t.Fatal("candidate changed")
	}
}

func TestReleaseRejectsMainAdvancingDuringPreparation(t *testing.T) {
	// Arrange: a prepared candidate was retained after rejected push.
	f := newReleaseFixture(t)
	hook := filepath.Join(f.remote, "hooks/pre-receive")
	write(t, hook, []byte("#!/bin/sh\nexit 1\n"))
	if err := os.Chmod(hook, 0700); err != nil {
		t.Fatal(err)
	}
	if out, err := f.invoke(t, "patch", f.source); err == nil {
		t.Fatal(out)
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	mustRun(t, f.repo, nil, "git", "commit", "--no-gpg-sign", "--allow-empty", "-m", "newer main")
	mustRun(t, f.repo, nil, "git", "push", "--no-signed", "origin", "main")
	before := mustRun(t, f.repo, nil, "git", "ls-remote", "--refs", f.remote)
	// Act.
	out, err := f.invoke(t, "resume")
	// Assert: unpublished tags cannot cause the branch to rewind to the older source.
	if err == nil || !strings.Contains(out, "fast-forward") {
		t.Fatalf("%v %s", err, out)
	}
	if got := mustRun(t, f.repo, nil, "git", "ls-remote", "--refs", f.remote); got != before {
		t.Fatal("remote changed")
	}
}

func TestReleaseRecoversMissingRemoteMainBeforePreparation(t *testing.T) {
	// Arrange: initial remote prerequisite fails before any candidate is prepared.
	f := newReleaseFixture(t)
	baseline := strings.Fields(f.initialRefs)[0]
	mustRun(t, f.repo, nil, "git", "--git-dir="+f.remote, "update-ref", "-d", "refs/heads/main")
	if out, err := f.invoke(t, "patch", f.source); err == nil {
		t.Fatal(out)
	}
	mustRun(t, f.repo, nil, "git", "--git-dir="+f.remote, "update-ref", "refs/heads/main", baseline)
	// Act.
	out, err := f.invoke(t, "patch", f.source)
	// Assert: preflight leaves no active transaction when the remote branch is absent.
	if err != nil {
		t.Fatalf("%v %s", err, out)
	}
	if got := mustRun(t, f.repo, nil, "git", "--git-dir="+f.remote, "rev-parse", "main"); got != f.source {
		t.Fatal("source was not published")
	}
}

func (f releaseFixture) snapshot(t *testing.T) string {
	t.Helper()
	snapshot := mustRun(t, f.repo, nil, "git", "rev-parse", "HEAD") +
		mustRun(t, f.repo, nil, "git", "status", "--porcelain", "--untracked-files=all") +
		mustRun(t, f.repo, nil, "git", "show-ref") +
		string(read(t, filepath.Join(f.repo, ".git/index")))
	err := filepath.WalkDir(f.repo, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == filepath.Join(f.repo, ".git") {
			return filepath.SkipDir
		}
		if !entry.IsDir() {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			snapshot += path + info.Mode().String() + string(read(t, path))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func invalidatePreflight(t *testing.T, f *releaseFixture, mode string) {
	t.Helper()
	switch mode {
	case "lock":
		if err := os.MkdirAll(filepath.Join(f.repo, ".git/library-releases/lock"), 0o755); err != nil {
			t.Fatal(err)
		}
		return
	case "module-path":
		write(t, filepath.Join(f.repo, "packages/test/go.mod"), []byte("module example.invalid/wrong\n\ngo 1.27.5\n"))
	case "root-malformed":
		write(t, filepath.Join(f.repo, "go.sum"), []byte("this is not wellformed\n"))
	case "malformed":
		write(t, filepath.Join(f.repo, "packages/test/go.sum"), []byte("this is not wellformed\n"))
	case "exclude":
		path := filepath.Join(f.repo, "packages/test/go.mod")
		write(t, path, append(read(t, path), []byte("\nexclude example.invalid/fixture v0.0.1\n")...))
	case "ignored":
		write(t, filepath.Join(f.repo, ".gitignore"), []byte("go.sum\n"))
	case "root-sum", "child-sum":
		dir := f.repo
		if mode == "child-sum" {
			dir = filepath.Join(dir, "packages/test")
		}
		write(t, filepath.Join(dir, "sums"), nil)
		if err := os.Symlink("sums", filepath.Join(dir, "go.sum")); err != nil {
			t.Fatal(err)
		}
	case "replace", "cycle":
		directive := "replace example.invalid/unrelated => ./unused"
		if mode == "cycle" {
			directive = "require example.invalid/fixture/packages/test v0.0.0"
		}
		path := filepath.Join(f.repo, "go.mod")
		write(t, path, append(read(t, path), []byte("\n"+directive+"\n")...))
	}
	mustRun(t, f.repo, nil, "git", "add", ".")
	mustRun(t, f.repo, nil, "git", "commit", "--no-gpg-sign", "-qm", "invalid manifest")
	f.source = mustRun(t, f.repo, nil, "git", "rev-parse", "HEAD")
}
func TestReleaseRejectsLockAndModulePathMismatch(t *testing.T) {
	for _, mode := range []string{"lock", "module-path", "root-sum", "child-sum", "replace", "cycle", "root-malformed", "malformed", "exclude", "ignored"} {
		t.Run(mode, func(t *testing.T) {
			// Arrange.
			f := newReleaseFixture(t)
			invalidatePreflight(t, &f, mode)
			before := f.snapshot(t)
			// Act.
			out, err := f.invoke(t, "patch", f.source)
			// Assert.
			if err == nil {
				t.Fatalf("unsafe release succeeded: %s", out)
			}
			if _, statErr := os.Lstat(filepath.Join(f.repo, ".git/library-releases/active")); !os.IsNotExist(statErr) {
				t.Fatalf("unexpected active: %v %s", statErr, out)
			}
			if dirs, err := filepath.Glob(
				filepath.Join(f.repo, ".git/library-releases/preflight.*"),
			); err != nil ||
				len(dirs) != 0 {
				t.Fatalf("preflight artifacts: %v %v", dirs, err)
			}
			if f.snapshot(t) != before ||
				mustRun(t, f.repo, nil, "git", "ls-remote", "--refs", f.remote) != f.initialRefs {
				t.Fatal("rejected release changed caller or remote")
			}
		})
	}
}

func TestReleaseRejectsRemoteConflictDuringRecovery(t *testing.T) {
	// Arrange: retain the candidate, then reserve its root tag for a different object.
	f := newReleaseFixture(t)
	hook := filepath.Join(f.remote, "hooks/pre-receive")
	write(t, hook, []byte("#!/bin/sh\nexit 1\n"))
	if err := os.Chmod(hook, 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := f.invoke(t, "patch", f.source); err == nil {
		t.Fatal(out)
	}
	record := filepath.Join(f.repo, ".git/library-releases/active")
	candidate := string(read(t, filepath.Join(record, "candidate")))
	baseline := strings.Fields(f.initialRefs)[0]
	mustRun(t, f.repo, nil, "git", "--git-dir="+f.remote, "update-ref", "refs/tags/v0.0.1", baseline)
	before := mustRun(t, f.repo, nil, "git", "ls-remote", "--refs", f.remote)
	caller := f.snapshot(t)
	// Act.
	if out, err := f.invoke(t, "inspect"); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	out, err := f.invoke(t, "resume")
	// Assert: collision blocks publication and preserves the candidate and existing refs.
	if err == nil {
		t.Fatalf("remote conflict accepted: %s", out)
	}
	if strings.TrimSpace(string(read(t, filepath.Join(record, "status")))) != "collision" ||
		string(read(t, filepath.Join(record, "candidate"))) != candidate {
		t.Fatal("conflict or candidate identity changed")
	}
	if f.snapshot(t) != caller || mustRun(t, f.repo, nil, "git", "ls-remote", "--refs", f.remote) != before {
		t.Fatal("recovery changed caller or remote")
	}
}

func TestReleaseUnsignedBreak(t *testing.T) {
	// Arrange.
	f := newReleaseFixture(t)
	git := func(args ...string) string { return mustRun(t, f.repo, nil, "git", args...) }
	git("--git-dir="+f.remote, "update-ref", "refs/tags/v0.4.2", strings.Fields(f.initialRefs)[0])
	before := git("ls-remote", "--refs", f.remote)
	for _, key := range []string{"commit.gpgSign", "tag.gpgSign", "push.gpgSign"} {
		git("config", key, "true")
	}
	git("config", "gpg.program", "/nonexistent/fixture")
	record := filepath.Join(f.repo, ".git/library-releases/active")
	// Act.
	out, err := f.invoke(t, "decline", "break", f.source)
	if err == nil || !strings.Contains(out, "aborted") || git("ls-remote", "--refs", f.remote) != before {
		t.Fatalf("decline: %v %s", err, out)
	}
	candidate := strings.TrimSpace(string(read(t, filepath.Join(record, "candidate"))))
	out, err = f.invoke(t, "resume")
	// Assert.
	if err != nil || candidate == f.source {
		t.Fatalf("resume: %v %s", err, out)
	}
	for _, ref := range []string{"v0.5.0", "packages/test/v0.5.0"} {
		if git("--git-dir="+f.remote, "rev-parse", "refs/tags/"+ref) != candidate {
			t.Fatal("wrong tag", ref)
		}
	}
	if strings.Contains(git("--git-dir="+f.remote, "cat-file", "-p", candidate), "gpgsig") {
		t.Fatal("signed candidate")
	}
}

func TestReleasePreflight(t *testing.T) {
	for _, mode := range []string{"missing-notice", "insteadOf", "pushInsteadOf"} {
		t.Run(mode, func(t *testing.T) {
			// Arrange.
			f := newReleaseFixture(t)
			if mode != "missing-notice" {
				mustRun(t, f.repo, nil, "git", "config", "url.ssh://example.invalid/."+mode, f.remote)
			}
			// Act.
			out, err := f.invoke(t, "break", f.source)
			// Assert.
			if err == nil ||
				!strings.Contains(
					out,
					map[bool]string{true: "NOTICE", false: "destination"}[mode == "missing-notice"],
				) {
				t.Fatalf("preflight: %v %s", err, out)
			}
			if _, err = os.Stat(filepath.Join(f.repo, ".git/library-releases/active")); !os.IsNotExist(err) {
				t.Fatal("unexpected active transaction")
			}
			if mustRun(t, filepath.Dir(f.remote), nil, "git", "ls-remote", "--refs", f.remote) != f.initialRefs {
				t.Fatal("remote changed")
			}
		})
	}
}

func TestReleaseFailedCandidate(t *testing.T) {
	// Arrange. An invalid nested package must fail external compilation.
	f := newReleaseFixture(t)
	git := func(args ...string) string { return mustRun(t, f.repo, nil, "git", args...) }
	write(t, filepath.Join(f.repo, "packages/test/bad.go"), []byte("package adapter\nvar _ = missing\n"))
	git("add", ".")
	git("commit", "--no-gpg-sign", "-qm", "broken graph")
	// Act.
	for _, args := range [][]string{{"patch", git("rev-parse", "HEAD")}, {"resume"}} {
		if out, err := f.invoke(t, args...); err == nil || git("ls-remote", "--refs", f.remote) != f.initialRefs {
			t.Fatalf("published broken graph: %v %s", err, out)
		}
	}
	if out, err := f.invoke(t, "abandon"); err != nil {
		t.Fatalf("abandon: %v %s", err, out)
	}
	git("rm", "packages/test/bad.go")
	git("commit", "--no-gpg-sign", "-qm", "repair graph")
	// Assert.
	if out, err := f.invoke(t, "patch", git("rev-parse", "HEAD")); err != nil {
		t.Fatalf(
			"restart: %v %s %s",
			err,
			out,
			read(t, filepath.Join(f.repo, ".git/library-releases/active/matrix.log")),
		)
	}
}

func TestReleaseRechecksEvidenceAndVersion(t *testing.T) {
	// Arrange. No push occurred. Keep the first candidate.
	f := newReleaseFixture(t)
	if out, err := f.invoke(t, "decline", "patch", f.source); err == nil || !strings.Contains(out, "aborted") {
		t.Fatal(out)
	}
	record := filepath.Join(f.repo, ".git/library-releases/active")
	gate := filepath.Join(record, "gate")
	original := read(t, gate)
	// Act and assert. Invalid proof must not be accepted or replaced.
	write(t, gate, []byte("wrong SHA\n"))
	if out, err := f.invoke(t, "resume"); err == nil || !strings.Contains(out, "proof changed") {
		t.Fatal(out)
	}
	write(t, gate, original)
	if mustRun(t, f.repo, nil, "git", "ls-remote", "--refs", f.remote) != f.initialRefs {
		t.Fatal("unexpected push")
	}
	// Arrange a competing release while the confirmation is pending.
	mustRun(
		t,
		f.repo,
		nil,
		"git",
		"--git-dir="+f.remote,
		"update-ref",
		"refs/tags/v0.1.0",
		strings.Fields(f.initialRefs)[0],
	)
	before := mustRun(t, f.repo, nil, "git", "ls-remote", "--refs", f.remote)
	// Act.
	out, err := f.invoke(t, "resume")
	// Assert.
	if err == nil || !strings.Contains(out, "version changed") ||
		mustRun(t, f.repo, nil, "git", "ls-remote", "--refs", f.remote) != before {
		t.Fatalf("stale release: %v %s", err, out)
	}
}

func TestReleaseChecksNoticeTarget(t *testing.T) {
	// Arrange.
	f := newReleaseFixture(t)
	git := func(args ...string) string { return mustRun(t, f.repo, nil, "git", args...) }
	for _, heading := range []string{"# memy v0.1.0 → v0.2.0", "# v0.1.01"} {
		write(t, filepath.Join(f.repo, "docs/releases/v0.1.0/NOTICE.md"), []byte(heading))
		git("add", ".")
		git("commit", "--no-gpg-sign", "-qm", "wrong target")
		// Act.
		out, err := f.invoke(t, "break", git("rev-parse", "HEAD"))
		// Assert.
		if err == nil || !strings.Contains(out, "NOTICE version mismatch") ||
			git("ls-remote", "--refs", f.remote) != f.initialRefs {
			t.Fatalf("notice: %v %s", err, out)
		}
	}
}

func TestReleaseRejectsSubstitutedRecord(t *testing.T) {
	// Arrange.
	f := newReleaseFixture(t)
	if out, err := f.invoke(t, "decline", "patch", f.source); err == nil || !strings.Contains(out, "aborted") {
		t.Fatal(out)
	}
	record := filepath.Join(f.repo, ".git/library-releases/active")
	if err := os.Remove(filepath.Join(record, "gate")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(record, "module-paths"), []byte("example.invalid/other\n"))
	// Act.
	out, err := f.invoke(t, "resume")
	// Assert.
	if err == nil || !strings.Contains(out, "module paths changed") {
		t.Fatal(out)
	}
	if _, err = os.Stat(filepath.Join(record, "gate")); !os.IsNotExist(err) {
		t.Fatal("replaced gate")
	}
	if mustRun(t, f.repo, nil, "git", "ls-remote", "--refs", f.remote) != f.initialRefs {
		t.Fatal("remote changed")
	}
}

func TestReleaseChecksBareDestination(t *testing.T) {
	// Arrange.
	f := newReleaseFixture(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(f.remote, link); err != nil {
		t.Fatal(err)
	}
	for _, dest := range []string{link, f.repo} {
		mustRun(t, f.repo, nil, "git", "remote", "set-url", "origin", dest)
		// Act.
		out, err := f.invoke(t, "patch", f.source)
		// Assert.
		if err == nil || !strings.Contains(out, "local origin must be bare") {
			t.Fatal(out)
		}
	}
}

func TestReleasePartialMain(t *testing.T) {
	// Arrange. Source advanced, then a transport failure left only main visible.
	f := newReleaseFixture(t)
	git := func(args ...string) string { return mustRun(t, f.repo, nil, "git", args...) }
	git("--git-dir="+f.remote, "update-ref", "refs/tags/sub/refs/tags/v0.8.0", strings.Fields(f.initialRefs)[0])
	nested := filepath.Join(f.repo, "packages/test/go.mod")
	write(t, nested, []byte(strings.ReplaceAll(string(read(t, nested)), "fixture =>", "fixture v0.0.0 =>")))
	write(t, filepath.Join(f.repo, "go.mod"), []byte("module \"example.invalid/fixture\"\n\ngo 1.27.5\n"))
	git("add", "go.mod", "packages/test/go.mod")
	git("commit", "--no-gpg-sign", "-qm", "quoted module")
	if out, err := f.invoke(
		t,
		"decline",
		"patch",
		git("rev-parse", "HEAD"),
	); err == nil ||
		!strings.Contains(out, "Version: v0.0.1") {
		t.Fatalf("prepare: %v %s", err, out)
	}
	record := filepath.Join(f.repo, ".git/library-releases/active")
	write(t, filepath.Join(record, "attempted"), []byte("yes\n"))
	write(t, filepath.Join(record, "status"), []byte("unknown\n"))
	git("push", "--no-signed", "origin", "main")
	before := git("ls-remote", "--refs", f.remote)
	// Act.
	out, err := f.invoke(t, "inspect")
	if err != nil || !strings.Contains(out, "status: partial") {
		t.Fatalf("inspect: %v %s", err, out)
	}
	attempted := filepath.Join(record, "attempted")
	if err = os.Remove(attempted); err != nil {
		t.Fatal(err)
	}
	if out, err = f.invoke(
		t,
		"resume",
	); err == nil || !strings.Contains(out, "invalid record attempted") ||
		git("ls-remote", "--refs", f.remote) != before {
		t.Fatalf("lost attempt: %v %s", err, out)
	}
	write(t, attempted, []byte("yes\n"))
	out, err = f.invoke(t, "resume")
	// Assert.
	if err == nil || !strings.Contains(out, "partial publication") || git("ls-remote", "--refs", f.remote) != before {
		t.Fatalf("partial: %v %s", err, out)
	}
}

func TestReleaseRejectsTruncatedInventory(t *testing.T) {
	// Arrange.
	f := newReleaseFixture(t)
	if out, err := f.invoke(t, "decline", "patch", f.source); err == nil || !strings.Contains(out, "aborted") {
		t.Fatal(out)
	}
	record := filepath.Join(f.repo, ".git/library-releases/active")
	for _, name := range []string{"refs", "files", "modules", "module-paths", "gate"} {
		path := filepath.Join(record, name)
		data := read(t, path)
		write(t, path, data[:len(data)-1])
		op := "inspect"
		if name == "gate" {
			op = "resume"
		}
		// Act.
		out, err := f.invoke(t, op)
		// Assert.
		if err == nil || strings.Contains(out, "status: complete") {
			t.Fatalf("%s accepted: %s", name, out)
		}
		write(t, path, data)
	}
	if mustRun(t, f.repo, nil, "git", "ls-remote", "--refs", f.remote) != f.initialRefs {
		t.Fatal("remote changed")
	}
}

func TestReleaseRejectsSpacedRewrite(t *testing.T) {
	// Arrange. Only the isolated checkout has a push rewrite.
	f := newReleaseFixture(t)
	if out, err := f.invoke(t, "decline", "patch", f.source); err == nil || !strings.Contains(out, "aborted") {
		t.Fatal(out)
	}
	checkout := filepath.Join(f.repo, ".git/library-releases/active/checkout")
	other := filepath.Join(t.TempDir(), "bare copy.git")
	mustRun(t, checkout, nil, "git", "init", "--bare", "--quiet", other)
	remote := strings.TrimSpace(string(read(t, filepath.Join(filepath.Dir(checkout), "remote"))))
	mustRun(t, checkout, nil, "git", "config", "url."+other+".pushInsteadOf", remote)
	mustRun(t, checkout, nil, "git", "remote", "add", "probe", remote)
	if mustRun(t, checkout, nil, "git", "remote", "get-url", "--push", "probe") != other {
		t.Fatal("fixture did not redirect")
	}
	// Act.
	out, err := f.invoke(t, "resume")
	// Assert.
	if err == nil || !strings.Contains(out, "push destination rewrite") {
		t.Fatalf("rewrite accepted: %v %s", err, out)
	}
	if mustRun(t, f.repo, nil, "git", "ls-remote", "--refs", other) != "" ||
		mustRun(t, f.repo, nil, "git", "ls-remote", "--refs", f.remote) != f.initialRefs {
		t.Fatal("unexpected publication")
	}
}

func TestReleaseInspectNeedsPreparedRefs(t *testing.T) {
	// Arrange. Lose the ref inventory after a verified delivery.
	f := newReleaseFixture(t)
	if out, err := f.invoke(t, "patch", f.source); err != nil {
		t.Fatal(out)
	}
	if err := os.Remove(filepath.Join(f.repo, ".git/library-releases/active/refs")); err != nil {
		t.Fatal(err)
	}
	before := mustRun(t, f.repo, nil, "git", "ls-remote", "--refs", f.remote)
	// Act.
	out, err := f.invoke(t, "inspect")
	// Assert.
	if err == nil || strings.Contains(out, "status: complete") || !strings.Contains(out, "invalid record refs") {
		t.Fatalf("stale state: %v %s", err, out)
	}
	if mustRun(t, f.repo, nil, "git", "ls-remote", "--refs", f.remote) != before {
		t.Fatal("inspect modified origin")
	}
}

func TestReleaseOnlyConfirmedTags(t *testing.T) {
	// Arrange a retained candidate with Git configured to include reachable annotated tags.
	f := newReleaseFixture(t)
	if out, err := f.invoke(t, "decline", "patch", f.source); err == nil || !strings.Contains(out, "aborted") {
		t.Fatalf("stage failed %v %s", err, out)
	}
	dir := filepath.Join(f.repo, ".git/library-releases/active/checkout")
	mustRun(t, dir, nil, "git", "config", "push.followTags", "true")
	mustRun(t, dir, nil, "git", "tag", "-a", "--no-sign", "-m", "other", "unrequested")
	// Act.
	out, err := f.invoke(t, "resume")
	// Assert.
	refs := mustRun(t, f.repo, nil, "git", "ls-remote", "--refs", f.remote)
	if err != nil || strings.Contains(refs, "refs/tags/unrequested") || len(strings.Split(refs, "\n")) != 3 {
		t.Fatalf("unexpected refs %s: %v %s", refs, err, out)
	}
}

func TestReleaseReplacesPublishedInternalSums(t *testing.T) {
	// Arrange a nested module using a prior published root without a replace.
	f := newReleaseFixture(t)
	work := t.TempDir()
	write(t, filepath.Join(work, "modules"), []byte(".\npackages/test\n"))
	write(
		t,
		filepath.Join(work, "module-paths"),
		[]byte("example.invalid/fixture\nexample.invalid/fixture/packages/test\n"),
	)
	env := []string{
		"GONOPROXY=none",
		"GOSUMDB=sum.golang.org",
		"GONOSUMDB=example.invalid/fixture",
		"GOPROXY=" + (&url.URL{Scheme: "file", Path: filepath.Join(work, "proxy")}).String(),
		"GOMODCACHE=" + t.TempDir(),
		"GOFLAGS=-modcacherw",
	}
	prepare := func(version string) {
		mustRun(t, f.repo, env, "python3", "scripts/candidate.py", version, work, "prepare")
	}
	prepare("v0.4.2")
	mustRun(t, f.repo, nil, "git", "add", ".")
	sum := filepath.Join(f.repo, "packages/test/go.sum")
	if !strings.Contains(string(read(t, sum)), "v0.4.2 ") {
		t.Fatal("missing old version")
	}
	// Act.
	prepare("v0.5.0")
	// Assert.
	if got := string(read(t, sum)); strings.Contains(got, "v0.4.2") || !strings.Contains(got, "v0.5.0 ") {
		t.Fatal(got)
	}
	mustRun(t, filepath.Dir(sum), env, "go", "mod", "tidy", "-diff")
}

func TestReleaseAbandonRetainsInitialMain(t *testing.T) {
	// Arrange a distinct initial remote main.
	f := newReleaseFixture(t)
	if out, err := f.invoke(t, "decline", "patch", f.source); err == nil || !strings.Contains(out, "aborted") {
		t.Fatalf("stage failed %v %s", err, out)
	}
	mustRun(t, f.repo, nil, "git", "push", "--atomic", "--no-signed", "origin", "main")
	// Act. A resume must not change the original observation used for abandonment.
	if out, err := f.invoke(t, "decline", "resume"); err == nil || !strings.Contains(out, "aborted") {
		t.Fatalf("resume %v %s", err, out)
	}
	out, err := f.invoke(t, "abandon")
	// Assert.
	if err == nil || !strings.Contains(out, "remote main changed") {
		t.Fatalf("abandon accepted after main changed: %v %s", err, out)
	}
}

func TestReleaseRequiresRecoveryState(t *testing.T) {
	// Arrange an unknown outcome after a previously confirmed attempt.
	f := newReleaseFixture(t)
	if out, err := f.invoke(t, "decline", "patch", f.source); err == nil || !strings.Contains(out, "aborted") {
		t.Fatal(out)
	}
	record := filepath.Join(f.repo, ".git/library-releases/active")
	write(t, filepath.Join(record, "status"), []byte("unknown\n"))
	write(t, filepath.Join(record, "attempted"), []byte("yes\n"))
	for _, field := range []string{"status", "attempted", "phase", "remote-main", "initial-main"} {
		t.Run(field, func(t *testing.T) {
			file := filepath.Join(record, field)
			previous := read(t, file)
			defer write(t, file, previous)
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{{"resume"}, {"patch", f.source}} {
				// Act.
				out, err := f.invoke(t, args...)
				// Assert.
				if err == nil || !strings.Contains(out, "invalid record") ||
					mustRun(t, f.repo, nil, "git", "ls-remote", "--refs", f.remote) != f.initialRefs {
					t.Fatalf("accepted missing %s: %v %s", field, err, out)
				}
			}
		})
	}
}

func TestReleaseProxyRejectsOmittedInputs(t *testing.T) {
	for _, name := range []string{"data/vendor/config.json", "data/vendor/foo/config.json", "data/link.json", "data/plain-link.json", ".hg_archival.txt", "data/.hg/info", "data/.svn/info", "data/.bzr/info", ".hidden/go.mod", "data/crlf.txt", "data/omitted.txt", "data/subst.txt", "data/bad?.txt", "data/CON.txt", "data/trailing."} {
		t.Run(name, func(t *testing.T) {
			// Arrange a module whose embed directory still works after a partial export.
			root, work := t.TempDir(), t.TempDir()
			mustRun(t, root, nil, "git", "init", "-q")
			write(t, filepath.Join(root, "go.mod"), []byte("module example.invalid/assets\n\ngo 1.27.5\n"))
			write(
				t,
				filepath.Join(root, "assets.go"),
				[]byte("package assets\nimport \"embed\"\n//go:embed data\nvar Files embed.FS\n"),
			)
			write(t, filepath.Join(root, "data/base.json"), []byte("{}"))
			stageProxyInput(t, root, name)
			materializeProxyInput(t, root, name)
			write(t, filepath.Join(work, "modules"), []byte(".\n"))
			write(t, filepath.Join(work, "module-paths"), []byte("example.invalid/assets\n"))
			// Act.
			out, err := command(
				t,
				root,
				nil,
				"python3",
				filepath.Join(rootDir(t), "scripts/candidate.py"),
				"v0.0.999",
				work,
				"prepare",
			)
			_, statErr := os.Stat(filepath.Join(work, "proxy"))
			// Assert.
			if err == nil || !strings.Contains(out, name) || !os.IsNotExist(statErr) {
				t.Fatalf("%s: %v %v %s", name, err, statErr, out)
			}
		})
	}
}

func stageProxyInput(t *testing.T, root, name string) {
	t.Helper()
	if strings.HasSuffix(name, "link.json") {
		if err := os.Symlink("base.json", filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	} else {
		write(t, filepath.Join(root, name), []byte("{}"))
	}
	switch name {
	case "data/crlf.txt":
		write(t, filepath.Join(root, name), []byte("line\n"))
	case "data/omitted.txt":
		write(t, filepath.Join(root, ".gitattributes"), []byte(name+" export-ignore\n"))
	case "data/subst.txt":
		write(t, filepath.Join(root, ".gitattributes"), []byte(name+" export-subst\n"))
		write(t, filepath.Join(root, name), []byte("$Format:%H$\n"))
	}
	mustRun(t, root, nil, "git", "add", ".")
}

func materializeProxyInput(t *testing.T, root, name string) {
	t.Helper()
	if name == "data/crlf.txt" {
		mustRun(t, root, nil, "git", "config", "core.autocrlf", "true")
		if err := os.Remove(filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
		mustRun(t, root, nil, "git", "checkout-index", "--", name)
		if string(read(t, filepath.Join(root, name))) != "line\r\n" {
			t.Fatal("expected CRLF")
		}
	}
	if name == "data/plain-link.json" {
		mustRun(t, root, nil, "git", "config", "core.symlinks", "false")
		if err := os.Remove(filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
		mustRun(t, root, nil, "git", "checkout-index", "--", name)
		info, err := os.Lstat(filepath.Join(root, name))
		if err != nil || !info.Mode().IsRegular() ||
			!strings.HasPrefix(mustRun(t, root, nil, "git", "ls-files", "--stage", name), "120000 ") {
			t.Fatalf("expected materialized symlink: %v %v", info, err)
		}
	}
}

func TestReleaseProxyRejectsTransformedBlobs(t *testing.T) {
	for _, name := range []string{"go.mod", "nested/go.mod", "LICENSE"} {
		t.Run(name, func(t *testing.T) {
			// Arrange. Checkout and git archive both honor eol=crlf, but Go reads the blob.
			root, work := t.TempDir(), t.TempDir()
			mustRun(t, root, nil, "git", "init", "-q")
			write(t, filepath.Join(root, ".gitattributes"), []byte("/"+name+" text eol=crlf\n"))
			write(t, filepath.Join(root, "LICENSE"), []byte("license\n"))
			for _, dir := range []string{".", "nested"} {
				write(
					t,
					filepath.Join(root, dir, "go.mod"),
					[]byte("module "+filepath.ToSlash(filepath.Join("example.invalid/assets", dir))+"\n\ngo 1.27.5\n"),
				)
				write(t, filepath.Join(root, dir, "assets.go"), []byte("package assets\n"))
			}
			mustRun(t, root, nil, "git", "add", ".")
			if err := os.Remove(filepath.Join(root, name)); err != nil {
				t.Fatal(err)
			}
			mustRun(t, root, nil, "git", "checkout-index", "--", name)
			if !strings.Contains(string(read(t, filepath.Join(root, name))), "\r\n") {
				t.Fatal("expected CRLF")
			}
			write(t, filepath.Join(work, "modules"), []byte(".\nnested\n"))
			write(
				t,
				filepath.Join(work, "module-paths"),
				[]byte("example.invalid/assets\nexample.invalid/assets/nested\n"),
			)
			// Act.
			out, err := command(
				t,
				root,
				nil,
				"python3",
				filepath.Join(rootDir(t), "scripts/candidate.py"),
				"v0.0.999",
				work,
				"prepare",
			)
			_, statErr := os.Stat(filepath.Join(work, "proxy"))
			// Assert.
			if err == nil || !strings.Contains(out, name) || !os.IsNotExist(statErr) {
				t.Fatalf("%s: %v %v %s", name, err, statErr, out)
			}
		})
	}
}
