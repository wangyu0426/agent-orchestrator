import assert from "node:assert/strict";
import { execFileSync, spawnSync } from "node:child_process";
import { EventEmitter } from "node:events";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";

import {
	RUN_MANIFEST_NAME,
	RUN_MANIFEST_VERSION,
	assertContainedRealDir,
	collectLocalCiRuns,
	ensureUidAlignedRunnerImage,
	isLauncherProcessActive,
	measureTreeBytes,
	pruneSharedCaches,
	readProcessStartTimeTicks,
	removeDisposableTree,
	resolveLocalCiLayout,
	retainRunDiagnostics,
	runLocalCi,
	writeJsonAtomic,
} from "./local-ci.mjs";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

function makeTestLayout(t) {
	const base = fs.mkdtempSync(path.join(os.tmpdir(), "ao-local-ci-test-"));
	t.after(() => fs.rmSync(base, { recursive: true, force: true }));
	const env = {
		AO_LOCAL_CI_ROOT: path.join(base, "local-ci"),
		LOCAL_CI_RUNNER_IMAGE: "test-runner:latest",
	};
	const layout = resolveLocalCiLayout({ env, homedir: base });
	fs.mkdirSync(layout.runsRoot, { recursive: true, mode: 0o700 });
	fs.mkdirSync(layout.sharedCacheDir, { recursive: true, mode: 0o777 });
	fs.mkdirSync(layout.stateDir, { recursive: true, mode: 0o700 });
	fs.mkdirSync(layout.logDir, { recursive: true, mode: 0o700 });
	return { base, env, layout };
}

function createFakeRun(layout, runId, manifestOverrides = {}, populate) {
	const runDir = path.join(layout.runsRoot, runId);
	fs.mkdirSync(runDir, { recursive: true, mode: 0o700 });
	const manifest = {
		version: RUN_MANIFEST_VERSION,
		runId,
		pid: 999_999,
		pidStartTimeTicks: "12345",
		sessionId: "agent-orchestrator-test",
		repoRoot: REPO_ROOT,
		dockerLabel: `ao.local_ci_run=${runId}`,
		createdAt: "2026-12-16T00:00:00.000Z",
		exitedAt: null,
		status: "running",
		exitCode: null,
		diagnosticsRetained: false,
		cleanupError: null,
		...manifestOverrides,
	};
	writeJsonAtomic(path.join(runDir, RUN_MANIFEST_NAME), manifest);
	if (populate) {
		populate(runDir);
	}
	return runDir;
}

function makeFakeSpawn({ exitCode = 0, signal = null, createArtifacts }) {
	return (_cmd, _args, spawnOpts) => {
		const child = new EventEmitter();
		child.pid = 424242;
		child.kill = (sig) => {
			setImmediate(() => child.emit("exit", null, sig));
		};
		setImmediate(() => {
			if (createArtifacts) {
				createArtifacts(spawnOpts.env);
			}
			if (!signal) {
				child.emit("exit", exitCode, null);
			}
		});
		return child;
	};
}

test("repeated successful runs do not accumulate workspaces and reuse shared caches", async (t) => {
	const { base, env, layout } = makeTestLayout(t);
	const goBuildCache = path.join(base, ".cache", "go-build");
	fs.mkdirSync(goBuildCache, { recursive: true });
	fs.writeFileSync(path.join(goBuildCache, "cache-entry.bin"), Buffer.alloc(4096, 7));

	// Seed runner once so hardlink-cloning is exercised across runs.
	fs.mkdirSync(layout.runnerSeedDir, { recursive: true });
	fs.writeFileSync(path.join(layout.runnerSeedDir, ".seeded"), "ok");
	fs.writeFileSync(path.join(layout.runnerSeedDir, "run.sh"), "#!/bin/sh\n");

	let simulatedWorkBytes = 0;
	for (let i = 1; i <= 3; i++) {
		const code = await runLocalCi(["run", "--all"], {
			env,
			layout,
			repoRoot: REPO_ROOT,
			readProcStat: () => ({ status: "alive", startTimeTicks: "100" }),
			listDockerContainers: () => [],
			spawnChild: makeFakeSpawn({
				exitCode: 0,
				createArtifacts: (childEnv) => {
					const workDir = childEnv.LOCAL_CI_WORKING_DIR;
					const nm = path.join(workDir, "runs", `local-ci-${i}-j1`, "work", "repo", "frontend", "node_modules", "pkg");
					fs.mkdirSync(nm, { recursive: true });
					const payload = Buffer.alloc(64 * 1024, i);
					fs.writeFileSync(path.join(nm, "bundle.js"), payload);
					simulatedWorkBytes += payload.length;
					// Shared cache write through symlinked cache dir persists across runs.
					const npmCache = path.join(workDir, "cache", "npm-cache");
					fs.mkdirSync(npmCache, { recursive: true });
					fs.writeFileSync(path.join(npmCache, "index.json"), `{"run":${i}}`);
				},
			}),
		});
		assert.equal(code, 0);
	}

	assert.equal(simulatedWorkBytes, 3 * 64 * 1024);
	// Controlled before/after check: 0 leftover disposable run dirs after 3 runs.
	assert.deepEqual(fs.readdirSync(layout.runsRoot), []);
	assert.equal(fs.readFileSync(path.join(layout.sharedCacheDir, "npm-cache", "index.json"), "utf8"), '{"run":3}');
	// Global Go build cache remains untouched.
	assert.equal(fs.existsSync(path.join(goBuildCache, "cache-entry.bin")), true);
});

test("failed and cancelled runs retain bounded diagnostics separately before reclaiming workspace", async (t) => {
	const { env, layout } = makeTestLayout(t);

	// 1. Failed run preserves diag + run-state + test-results, drops disposable node_modules.
	const failCode = await runLocalCi(["run", "--workflow", "frontend.yml"], {
		env,
		layout,
		repoRoot: REPO_ROOT,
		readProcStat: () => ({ status: "alive", startTimeTicks: "100" }),
		listDockerContainers: () => [],
		spawnChild: makeFakeSpawn({
			exitCode: 1,
			createArtifacts: (childEnv) => {
				const workDir = childEnv.LOCAL_CI_WORKING_DIR;
				fs.mkdirSync(path.join(workDir, "runs", "run-1"), { recursive: true });
				fs.writeFileSync(path.join(workDir, "runs", "run-1", "run-state.json"), '{"status":"failed"}');
				fs.mkdirSync(path.join(workDir, "runs", "local-ci-1-j1", "diag"), { recursive: true });
				fs.writeFileSync(path.join(workDir, "runs", "local-ci-1-j1", "diag", "worker.log"), "trace line\n");
				const testResults = path.join(workDir, "runs", "local-ci-1-j1", "work", "repo", "frontend", "test-results");
				fs.mkdirSync(testResults, { recursive: true });
				fs.writeFileSync(path.join(testResults, "failure.txt"), "assertion failed\n");
				const nm = path.join(workDir, "runs", "local-ci-1-j1", "work", "repo", "frontend", "node_modules");
				fs.mkdirSync(nm, { recursive: true });
				fs.writeFileSync(path.join(nm, "huge.bin"), Buffer.alloc(128 * 1024, 1));
			},
		}),
	});
	assert.equal(failCode, 1);
	assert.deepEqual(fs.readdirSync(layout.runsRoot), []);
	const diagDirs = fs.readdirSync(layout.retainedDiagnosticsDir);
	assert.equal(diagDirs.length, 1);
	const retained = path.join(layout.retainedDiagnosticsDir, diagDirs[0]);
	assert.equal(fs.readFileSync(path.join(retained, "runs", "run-1", "run-state.json"), "utf8"), '{"status":"failed"}');
	assert.equal(fs.readFileSync(path.join(retained, "runs", "local-ci-1-j1", "diag", "worker.log"), "utf8"), "trace line\n");
	assert.equal(fs.readFileSync(path.join(retained, "runs", "local-ci-1-j1", "work", "repo", "frontend", "test-results", "failure.txt"), "utf8"), "assertion failed\n");
	assert.equal(fs.existsSync(path.join(retained, "runs", "local-ci-1-j1", "work", "repo", "frontend", "node_modules")), false);

	// 2. Cancelled run via SIGTERM cleans workspace and records cancelled status in retained manifest.
	const cancelPromise = runLocalCi(["run", "--all"], {
		env,
		layout,
		repoRoot: REPO_ROOT,
		readProcStat: () => ({ status: "alive", startTimeTicks: "100" }),
		listDockerContainers: () => [],
		spawnChild: makeFakeSpawn({
			signal: "SIGTERM",
			createArtifacts: (childEnv) => {
				const nm = path.join(childEnv.LOCAL_CI_WORKING_DIR, "runs", "local-ci-2-j1", "work", "node_modules");
				fs.mkdirSync(nm, { recursive: true });
				fs.writeFileSync(path.join(nm, "lib.js"), "x");
			},
		}),
	});
	// Give child spawn a tick then emit SIGTERM to launcher.
	setTimeout(() => process.emit("SIGTERM"), 25);
	const cancelCode = await cancelPromise;
	assert.equal(cancelCode, 128 + os.constants.signals.SIGTERM);
	assert.deepEqual(fs.readdirSync(layout.runsRoot), []);
	const allDiag = fs.readdirSync(layout.retainedDiagnosticsDir).sort();
	assert.equal(allDiag.length, 2);
	const cancelledManifest = JSON.parse(fs.readFileSync(path.join(layout.retainedDiagnosticsDir, allDiag[1], RUN_MANIFEST_NAME), "utf8"));
	assert.equal(cancelledManifest.status, "cancelled");
});

test("retainRunDiagnostics enforces byte caps and skips symlinks", (t) => {
	const { layout } = makeTestLayout(t);
	const externalSecret = path.join(layout.stateDir, "secret.txt");
	fs.writeFileSync(externalSecret, "do-not-copy");

	const runDir = createFakeRun(layout, "run-cap", {}, (dir) => {
		const diag = path.join(dir, "runs", "local-ci-9-j1", "diag");
		fs.mkdirSync(diag, { recursive: true });
		fs.writeFileSync(path.join(diag, "small.log"), "ok");
		fs.writeFileSync(path.join(diag, "oversize.log"), Buffer.alloc(2048, 65));
		fs.symlinkSync(externalSecret, path.join(diag, "leak.log"));
	});

	const dest = path.join(layout.retainedDiagnosticsDir, "run-cap");
	const summary = retainRunDiagnostics(runDir, dest, { maxTotalBytes: 1024, maxFileBytes: 1024 });
	assert.equal(summary.truncated, true);
	assert.equal(fs.existsSync(path.join(dest, "runs", "local-ci-9-j1", "diag", "small.log")), true);
	assert.equal(fs.existsSync(path.join(dest, "runs", "local-ci-9-j1", "diag", "oversize.log")), false);
	assert.equal(fs.existsSync(path.join(dest, "runs", "local-ci-9-j1", "diag", "leak.log")), false);
});

test("orphan recovery reclaims crashed runs and fails closed on active or unknown liveness", (t) => {
	const { layout } = makeTestLayout(t);

	// 1. Orphaned run (dead pid, no active container) -> eligible & reclaimed.
	const orphanDir = createFakeRun(
		layout,
		"run-orphan",
		{ pid: 11111, pidStartTimeTicks: "555", childPid: 11112, childPidStartTimeTicks: "556" },
		(dir) => {
			fs.mkdirSync(path.join(dir, "runs", "local-ci-1-j1", "diag"), { recursive: true });
			fs.writeFileSync(path.join(dir, "runs", "local-ci-1-j1", "diag", "crash.log"), "oom\n");
			fs.mkdirSync(path.join(dir, "runs", "local-ci-1-j1", "work", "node_modules"), { recursive: true });
			fs.writeFileSync(path.join(dir, "runs", "local-ci-1-j1", "work", "node_modules", "a.js"), Buffer.alloc(32768, 3));
		},
	);

	// 2. PID reused by unrelated process -> still treated as dead original launcher.
	const reusedPidDir = createFakeRun(
		layout,
		"run-reused-pid",
		{ pid: 22222, pidStartTimeTicks: "100" },
		(dir) => {
			fs.mkdirSync(path.join(dir, "runs", "local-ci-2-j1", "work"), { recursive: true });
			fs.writeFileSync(path.join(dir, "runs", "local-ci-2-j1", "work", "tmp.bin"), Buffer.alloc(1024, 4));
		},
	);

	// 3. Active launcher -> MUST BE PROTECTED.
	const activeDir = createFakeRun(layout, "run-active", { pid: 33333, pidStartTimeTicks: "900" });

	// 4. Dead launcher, active runner container -> MUST BE PROTECTED.
	const activeContainerDir = createFakeRun(layout, "run-active-container", { pid: 44444, pidStartTimeTicks: "901" });

	// 5. Unknown proc liveness -> MUST BE PROTECTED.
	const unknownProcDir = createFakeRun(layout, "run-unknown-proc", { pid: 55555, pidStartTimeTicks: "902" });

	// 6. Unowned directory (missing manifest) -> MUST BE SKIPPED.
	const unownedDir = path.join(layout.runsRoot, "foreign-dir");
	fs.mkdirSync(unownedDir, { recursive: true });
	fs.writeFileSync(path.join(unownedDir, "keep.txt"), "keep");

	const fakeProc = (pid) => {
		if (pid === 11111 || pid === 11112 || pid === 44444) {
			return { status: "dead" };
		}
		if (pid === 22222) {
			return { status: "alive", startTimeTicks: "99999" }; // PID reused!
		}
		if (pid === 33333) {
			return { status: "alive", startTimeTicks: "900" };
		}
		return { status: "unknown", reason: "permission denied reading /proc" };
	};
	const fakeContainers = () => [
		{ id: "c-dead", name: "local-ci-1-j1", state: "exited", pidLabel: "11112", runLabel: "run-orphan" },
		{ id: "c-live", name: "local-ci-4-j1", state: "running", pidLabel: "44444", runLabel: "run-active-container" },
	];
	const removedContainers = [];

	// Dry-run inventory must not mutate anything.
	const dry = collectLocalCiRuns({
		layout,
		dryRun: true,
		readProcStat: fakeProc,
		listDockerContainers: fakeContainers,
	});
	assert.equal(dry.dryRun, true);
	assert.equal(dry.eligible, 2);
	assert.equal(dry.removed, 0);
	assert.ok(dry.reclaimableBytes > 32768);
	assert.equal(fs.existsSync(orphanDir), true);
	assert.equal(fs.existsSync(reusedPidDir), true);

	// Real GC pass reclaims only run-orphan and run-reused-pid, retains diagnostics, preserves active/unknown/unowned.
	const gc = collectLocalCiRuns({
		layout,
		dryRun: false,
		readProcStat: fakeProc,
		listDockerContainers: fakeContainers,
		removeContainers: (ids) => removedContainers.push(...ids),
	});
	assert.equal(gc.removed, 2);
	assert.equal(gc.reclaimedBytes, dry.reclaimableBytes);
	assert.deepEqual(removedContainers, ["c-dead"]);
	assert.equal(fs.existsSync(orphanDir), false);
	assert.equal(fs.existsSync(reusedPidDir), false);
	assert.equal(fs.existsSync(activeDir), true);
	assert.equal(fs.existsSync(activeContainerDir), true);
	assert.equal(fs.existsSync(unknownProcDir), true);
	assert.equal(fs.existsSync(unownedDir), true);
	assert.equal(
		fs.readFileSync(path.join(layout.retainedDiagnosticsDir, "run-orphan", "runs", "local-ci-1-j1", "diag", "crash.log"), "utf8"),
		"oom\n",
	);

	// Idempotent second pass.
	const gc2 = collectLocalCiRuns({
		layout,
		dryRun: false,
		readProcStat: fakeProc,
		listDockerContainers: fakeContainers,
	});
	assert.equal(gc2.removed, 0);
	assert.equal(gc2.reclaimedBytes, 0);

	// Fail closed when Docker probe is unavailable on a run with exitedAt === null.
	const dockerDownGc = collectLocalCiRuns({
		layout,
		dryRun: true,
		readProcStat: () => ({ status: "dead" }),
		listDockerContainers: () => {
			throw new Error("Cannot connect to the Docker daemon");
		},
	});
	const activeEntry = dockerDownGc.entries.find((e) => e.runId === "run-active");
	assert.equal(activeEntry?.action, "skipped");
	assert.match(activeEntry?.reason ?? "", /docker probe failed/);
});

test("path containment rejects symlink escapes and mount crossings, and EACCES invokes scoped container helper or surfaces errors", (t) => {
	const { base, layout } = makeTestLayout(t);
	const outsideDir = path.join(base, "outside");
	fs.mkdirSync(outsideDir, { recursive: true });
	fs.writeFileSync(path.join(outsideDir, "precious.txt"), "do-not-delete");

	const symlinkRun = path.join(layout.runsRoot, "run-symlink");
	fs.symlinkSync(outsideDir, symlinkRun);
	assert.throws(() => assertContainedRealDir(layout.runsRoot, symlinkRun), /not a real directory/);

	const gcSymlink = collectLocalCiRuns({ layout, dryRun: false });
	assert.equal(gcSymlink.entries[0].action, "skipped");
	assert.equal(fs.readFileSync(path.join(outsideDir, "precious.txt"), "utf8"), "do-not-delete");

	// EACCES fallback invokes scoped container helper only on the target runDir.
	const targetDir = createFakeRun(layout, "run-eacces", { exitedAt: "2026-12-16T00:01:00.000Z", status: "passed" });
	const expectedRealTarget = fs.realpathSync(targetDir);
	let helperTarget = null;
	let firstAttempt = true;
	const res = removeDisposableTree(layout.runsRoot, targetDir, {
		rmSync: (p, opts) => {
			if (firstAttempt) {
				firstAttempt = false;
				const err = new Error("EACCES: permission denied");
				err.code = "EACCES";
				throw err;
			}
			fs.rmSync(p, opts);
		},
		containerRemover: (p) => {
			helperTarget = p;
		},
	});
	assert.equal(res.usedContainerHelper, true);
	assert.equal(helperTarget, expectedRealTarget);
	assert.equal(fs.existsSync(targetDir), false);

	// Failure in container helper surfaces cleanup failure and records cleanupError on manifest.
	const failedDir = createFakeRun(layout, "run-fail-clean", { exitedAt: "2026-12-16T00:01:00.000Z", status: "failed" });
	const gcFail = collectLocalCiRuns({
		layout,
		dryRun: false,
		readProcStat: () => ({ status: "dead" }),
		listDockerContainers: () => [],
		rmSync: () => {
			const err = new Error("EACCES: permission denied");
			err.code = "EACCES";
			throw err;
		},
		containerRemover: () => {
			throw new Error("docker cleanup daemon unavailable");
		},
	});
	assert.equal(gcFail.removed, 0);
	assert.equal(gcFail.entries[0].action, "failed");
	assert.match(gcFail.entries[0].error, /docker cleanup daemon unavailable/);
	const persisted = JSON.parse(fs.readFileSync(path.join(failedDir, RUN_MANIFEST_NAME), "utf8"));
	assert.match(persisted.cleanupError, /docker cleanup daemon unavailable/);
});

test("shared caches enforce bounded retention and stay protected during active runs", (t) => {
	const { base, layout } = makeTestLayout(t);
	const nmv2 = path.join(layout.sharedCacheDir, "node-modules-v2", "org-repo", "pnpm");
	const nowMs = Date.UTC(2026, 11, 16, 12, 0, 0);

	// Create 4 lockfile snapshots and 1 abandoned staging entry (>24h).
	for (let i = 1; i <= 4; i++) {
		const dir = path.join(nmv2, `hash-${i}`);
		fs.mkdirSync(dir, { recursive: true });
		fs.writeFileSync(path.join(dir, "complete.json"), "{}");
		const mtime = new Date(nowMs - (5 - i) * 3600 * 1000);
		fs.utimesSync(dir, mtime, mtime);
	}
	const staleStaging = path.join(nmv2, "hash-9.staging-123");
	fs.mkdirSync(staleStaging, { recursive: true });
	const staleTime = new Date(nowMs - 48 * 3600 * 1000);
	fs.utimesSync(staleStaging, staleTime, staleTime);

	// Old aged cache bucket (>14d).
	const agedRemote = path.join(layout.sharedCacheDir, "remote-workflows");
	fs.mkdirSync(agedRemote, { recursive: true });
	fs.writeFileSync(path.join(agedRemote, "wf.yml"), "name: old");
	const oldTime = new Date(nowMs - 20 * 24 * 3600 * 1000);
	fs.utimesSync(agedRemote, oldTime, oldTime);

	// Separate Go build cache must never be touched.
	const goBuild = path.join(base, "go-build");
	fs.mkdirSync(goBuild, { recursive: true });
	fs.writeFileSync(path.join(goBuild, "00"), "go-artifact");

	// Active run blocks shared cache pruning.
	const activeRun = createFakeRun(layout, "run-busy", { pid: process.pid, pidStartTimeTicks: readProcessStartTimeTicks(process.pid).startTimeTicks ?? null });
	const blocked = pruneSharedCaches({ layout, now: () => nowMs, retainSnapshots: 2, cacheRetainDays: 14 });
	assert.equal(blocked.skipped, true);
	assert.equal(fs.existsSync(path.join(nmv2, "hash-1")), true);
	fs.rmSync(activeRun, { recursive: true, force: true });

	// Dry-run reports reclaimable cache bytes without deleting.
	const dryCache = pruneSharedCaches({ layout, dryRun: true, now: () => nowMs, retainSnapshots: 2, cacheRetainDays: 14 });
	assert.equal(dryCache.skipped, false);
	assert.ok(dryCache.reclaimableBytes > 0);
	assert.equal(fs.existsSync(path.join(nmv2, "hash-1")), true);

	// Real prune keeps newest 2 snapshots, removes hash-1, hash-2, staleStaging, and agedRemote.
	const pruned = pruneSharedCaches({ layout, dryRun: false, now: () => nowMs, retainSnapshots: 2, cacheRetainDays: 14 });
	assert.equal(pruned.skipped, false);
	assert.equal(fs.existsSync(path.join(nmv2, "hash-1")), false);
	assert.equal(fs.existsSync(path.join(nmv2, "hash-2")), false);
	assert.equal(fs.existsSync(path.join(nmv2, "hash-3")), true);
	assert.equal(fs.existsSync(path.join(nmv2, "hash-4")), true);
	assert.equal(fs.existsSync(staleStaging), false);
	assert.equal(fs.existsSync(agedRemote), false);
	assert.equal(fs.existsSync(path.join(goBuild, "00")), true);
});

test("process liveness helper handles dead, active, and malformed proc entries", (t) => {
	const proc = fs.mkdtempSync(path.join(os.tmpdir(), "ao-proc-test-"));
	t.after(() => fs.rmSync(proc, { recursive: true, force: true }));

	fs.mkdirSync(path.join(proc, "101"));
	fs.writeFileSync(path.join(proc, "101", "stat"), "101 (node (worker)) S 1 101 101 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 77777 0 0\n");
	const active = isLauncherProcessActive({ pid: 101, pidStartTimeTicks: "77777" }, { procRoot: proc, platform: "linux" });
	assert.equal(active.state, "active");

	const reused = isLauncherProcessActive({ pid: 101, pidStartTimeTicks: "11111" }, { procRoot: proc, platform: "linux" });
	assert.equal(reused.state, "exited");

	const dead = isLauncherProcessActive({ pid: 999, pidStartTimeTicks: "11111" }, { procRoot: proc, platform: "linux" });
	assert.equal(dead.state, "exited");
});

test("CLI status --json and gc --dry-run --json work end-to-end", (t) => {
	const { env, layout } = makeTestLayout(t);
	createFakeRun(layout, "run-cli-orphan", { pid: 999_998, pidStartTimeTicks: "1", exitedAt: "2026-12-16T00:00:00.000Z" }, (dir) => {
		fs.mkdirSync(path.join(dir, "runs", "local-ci-1-j1", "work"), { recursive: true });
		fs.writeFileSync(path.join(dir, "runs", "local-ci-1-j1", "work", "file.bin"), Buffer.alloc(2048, 9));
	});

	const script = fileURLToPath(new URL("./local-ci.mjs", import.meta.url));
	const res = spawnSync(process.execPath, [script, "status", "--json"], {
		env: { ...process.env, ...env },
		encoding: "utf8",
	});
	assert.equal(res.status, 0, res.stderr);
	const parsed = JSON.parse(res.stdout);
	assert.equal(parsed.runs.dryRun, true);
	assert.equal(parsed.runs.eligible, 1);
	assert.equal(parsed.runs.removed, 0);
	assert.ok(parsed.runs.reclaimableBytes >= 2048);
	assert.equal(parsed.caches.goBuildCacheSeparate, true);
});

function dockerIsAvailable() {
	try {
		execFileSync("docker", ["info"], { stdio: ["pipe", "pipe", "pipe"] });
		return true;
	} catch {
		return false;
	}
}

test("docker integration: unprivileged cleanup removes container-created root/1001 node_modules without sudo and UID-aligned runner creates host-owned files", { skip: !dockerIsAvailable() }, (t) => {
	const { layout } = makeTestLayout(t);
	const sessionLabel = process.env.AO_SESSION_ID ? ["--label", `ao.session=${process.env.AO_SESSION_ID}`] : [];

	// 1. Simulate a container: job (UID 0:0) or upstream actions-runner (UID 1001:1001) creating 0755 node_modules.
	const runDir = createFakeRun(layout, "run-docker-owned", { exitedAt: "2026-12-16T00:05:00.000Z", status: "passed" });
	const workDir = path.join(runDir, "runs", "local-ci-1-j1", "work");
	fs.mkdirSync(workDir, { recursive: true, mode: 0o777 });
	fs.chmodSync(workDir, 0o777);

	execFileSync(
		"docker",
		[
			"run",
			"--rm",
			"--user",
			"1001:1001",
			...sessionLabel,
			"-v",
			`${workDir}:/work:rw`,
			"--entrypoint",
			"sh",
			"node:22.23.3-bookworm-slim",
			"-c",
			"umask 022 && mkdir -p /work/agent-orchestrator/frontend/node_modules/pkg && printf 'hello' > /work/agent-orchestrator/frontend/node_modules/pkg/index.js",
		],
		{ stdio: ["pipe", "pipe", "pipe"] },
	);

	// Confirm unprivileged host fs.rmSync on workDir fails with EACCES when UID is 1001:1001.
	assert.throws(
		() => fs.rmSync(workDir, { recursive: true, force: false }),
		(err) => err && (err.code === "EACCES" || err.code === "EPERM"),
	);

	// Controlled before/after check: our gc recovers it without sudo!
	const beforeBytes = measureTreeBytes(runDir);
	assert.ok(beforeBytes > 0);
	const gc = collectLocalCiRuns({ layout, dryRun: false, readProcStat: () => ({ status: "dead" }) });
	assert.equal(gc.removed, 1);
	assert.equal(gc.entries[0].usedContainerHelper, true);
	assert.equal(gc.reclaimedBytes, beforeBytes);
	assert.equal(fs.existsSync(runDir), false);

	// 2. Verify UID-aligned runner image from .github/local-ci/Dockerfile writes host-owned files directly.
	const imageTag = ensureUidAlignedRunnerImage(REPO_ROOT);
	assert.ok(imageTag, "expected UID-aligned runner image tag");
	const uidWork = path.join(layout.runsRoot, "uid-check");
	fs.mkdirSync(uidWork, { recursive: true });
	execFileSync(
		"docker",
		[
			"run",
			"--rm",
			...sessionLabel,
			"-v",
			`${uidWork}:/work:rw`,
			"--entrypoint",
			"sh",
			imageTag,
			"-c",
			"umask 022 && mkdir -p /work/frontend/node_modules/pkg && touch /work/frontend/node_modules/pkg/index.js",
		],
		{ stdio: ["pipe", "pipe", "pipe"] },
	);
	const st = fs.statSync(path.join(uidWork, "frontend", "node_modules", "pkg", "index.js"));
	assert.equal(st.uid, process.getuid());
	assert.equal(st.gid, process.getgid());
	// Ordinary unprivileged rmSync succeeds directly!
	fs.rmSync(uidWork, { recursive: true, force: true });
	assert.equal(fs.existsSync(uidWork), false);
});
