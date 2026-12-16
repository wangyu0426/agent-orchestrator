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
	RUNNER_SEED_MANIFEST_NAME,
	acquireLockDir,
	assertContainedRealDir,
	bootstrapTrustedRunnerSeed,
	buildScopedContainerCleanupScript,
	collectLocalCiRuns,
	ensureUidAlignedRunnerImage,
	inspectOwnedProcesses,
	inspectRunContainers,
	isLauncherProcessActive,
	measureTreeBytes,
	prepareRunnerSeedInRun,
	pruneSharedCaches,
	readMountPoints,
	readPidNamespace,
	readProcessStartTimeTicks,
	removeDisposableTree,
	resolveLocalCiLayout,
	retainRunDiagnostics,
	runLocalCi,
	verifyTreeContainment,
	verifyTrustedRunnerSeed,
	workflowUsesContainerJobs,
	writeJsonAtomic,
} from "./local-ci.mjs";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const CURRENT_PID_NS = readPidNamespace();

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
	fs.mkdirSync(layout.leasesDir, { recursive: true, mode: 0o700 });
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
		pidNamespace: CURRENT_PID_NS,
		pgid: null,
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

function makeFakeSpawn({ exitCode = 0, signal = null, childPid = 424242, createArtifacts }) {
	return (_cmd, _args, spawnOpts) => {
		const child = new EventEmitter();
		child.pid = childPid;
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

function makeFakeProcTree(t, ns = CURRENT_PID_NS) {
	const proc = fs.mkdtempSync(path.join(os.tmpdir(), "ao-proc-tree-"));
	t.after(() => fs.rmSync(proc, { recursive: true, force: true }));
	fs.mkdirSync(path.join(proc, "self", "ns"), { recursive: true });
	fs.symlinkSync(ns || "pid:[4026531836]", path.join(proc, "self", "ns", "pid"));
	const addProc = (pid, { comm = "node", pgid = pid, startTimeTicks = "100", envEntries = [] } = {}) => {
		const dir = path.join(proc, String(pid));
		fs.mkdirSync(dir, { recursive: true });
		fs.writeFileSync(
			path.join(dir, "stat"),
			`${pid} (${comm}) S 1 ${pgid} ${pgid} 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 ${startTimeTicks} 0 0\n`,
		);
		fs.writeFileSync(path.join(dir, "environ"), envEntries.join("\0") + "\0");
	};
	return { proc, addProc };
}

test("repeated successful runs do not accumulate workspaces and reuse shared caches", async (t) => {
	const { base, env, layout } = makeTestLayout(t);
	const goBuildCache = path.join(base, ".cache", "go-build");
	fs.mkdirSync(goBuildCache, { recursive: true });
	fs.writeFileSync(path.join(goBuildCache, "cache-entry.bin"), Buffer.alloc(4096, 7));

	bootstrapTrustedRunnerSeed(layout, {
		seedImage: "trusted-runner:latest",
		inspectImageId: () => "sha256:trusted-seed-1",
		extractRunnerTree: (_img, destDir) => {
			fs.writeFileSync(path.join(destDir, "run.sh"), "#!/bin/sh\n");
		},
	});

	let simulatedWorkBytes = 0;
	for (let i = 1; i <= 3; i++) {
		const code = await runLocalCi(["run", "--all"], {
			env,
			layout,
			repoRoot: REPO_ROOT,
			readProcStat: () => ({ status: "dead" }),
			inspectOwnedProcesses: () => ({ state: "exited", reason: "dead" }),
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
					const npmCache = path.join(workDir, "cache", "npm-cache");
					fs.mkdirSync(npmCache, { recursive: true });
					fs.writeFileSync(path.join(npmCache, "index.json"), `{"run":${i}}`);
				},
			}),
		});
		assert.equal(code, 0);
	}

	assert.equal(simulatedWorkBytes, 3 * 64 * 1024);
	assert.deepEqual(fs.readdirSync(layout.runsRoot), []);
	assert.deepEqual(fs.readdirSync(layout.leasesDir), []);
	assert.equal(fs.readFileSync(path.join(layout.sharedCacheDir, "npm-cache", "index.json"), "utf8"), '{"run":3}');
	assert.equal(fs.existsSync(path.join(goBuildCache, "cache-entry.bin")), true);
});

test("failed and cancelled runs retain bounded diagnostics separately before reclaiming workspace", async (t) => {
	const { env, layout } = makeTestLayout(t);

	const failCode = await runLocalCi(["run", "--workflow", "frontend.yml"], {
		env,
		layout,
		repoRoot: REPO_ROOT,
		readProcStat: () => ({ status: "dead" }),
		inspectOwnedProcesses: () => ({ state: "exited", reason: "dead" }),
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

	const cancelPromise = runLocalCi(["run", "--all"], {
		env,
		layout,
		repoRoot: REPO_ROOT,
		readProcStat: () => ({ status: "dead" }),
		inspectOwnedProcesses: () => ({ state: "exited", reason: "dead" }),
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
	setTimeout(() => process.emit("SIGTERM"), 25);
	const cancelCode = await cancelPromise;
	assert.equal(cancelCode, 128 + os.constants.signals.SIGTERM);
	assert.deepEqual(fs.readdirSync(layout.runsRoot), []);
	const allDiag = fs.readdirSync(layout.retainedDiagnosticsDir).sort();
	assert.equal(allDiag.length, 2);
	const cancelledManifest = JSON.parse(fs.readFileSync(path.join(layout.retainedDiagnosticsDir, allDiag[1], RUN_MANIFEST_NAME), "utf8"));
	assert.equal(cancelledManifest.status, "cancelled");
});

test("P1-01: finalizeWorkspace fails closed on surviving grandchild, surviving container, Docker failure, or container teardown failure", async (t) => {
	const { env, layout } = makeTestLayout(t);

	// 1. Direct child (npx) exits 0, but a grandchild with AO_LOCAL_CI_RUN_ID survives in /proc.
	{
		const { proc, addProc } = makeFakeProcTree(t);
		addProc(process.pid, { startTimeTicks: readProcessStartTimeTicks(process.pid).startTimeTicks });
		let spawnedRunId = null;
		const code = await runLocalCi(["run", "--all"], {
			env,
			layout,
			repoRoot: REPO_ROOT,
			procRoot: proc,
			listDockerContainers: () => [],
			spawnChild: makeFakeSpawn({
				exitCode: 0,
				createArtifacts: (childEnv) => {
					spawnedRunId = childEnv.AO_LOCAL_CI_RUN_ID;
					addProc(777001, {
						pgid: 424242,
						startTimeTicks: "888",
						envEntries: [`AO_LOCAL_CI_RUN_ID=${spawnedRunId}`],
					});
				},
			}),
		});
		assert.equal(code, 0);
		const runDirs = fs.readdirSync(layout.runsRoot);
		assert.equal(runDirs.length, 1);
		const mf = JSON.parse(fs.readFileSync(path.join(layout.runsRoot, runDirs[0], RUN_MANIFEST_NAME), "utf8"));
		assert.equal(mf.exitedAt, null);
		assert.equal(mf.status, "active_descendants");
		assert.equal(fs.existsSync(path.join(layout.leasesDir, `${spawnedRunId}.json`)), true);
		fs.rmSync(path.join(layout.runsRoot, runDirs[0]), { recursive: true, force: true });
		fs.rmSync(path.join(layout.leasesDir, `${spawnedRunId}.json`), { force: true });
	}

	// 2. Direct child exits 0, but a container mounted to runDir is still running.
	{
		const code = await runLocalCi(["run", "--all"], {
			env,
			layout,
			repoRoot: REPO_ROOT,
			inspectOwnedProcesses: () => ({ state: "exited", reason: "dead" }),
			listDockerContainers: () => {
				const dirs = fs.readdirSync(layout.runsRoot);
				return [
					{
						id: "cont-live",
						name: "local-ci-1-j1",
						state: "running",
						labels: {},
						mounts: [path.join(layout.runsRoot, dirs[0], "runs", "local-ci-1-j1", "work")],
						networks: [],
					},
				];
			},
			spawnChild: makeFakeSpawn({ exitCode: 0 }),
		});
		assert.equal(code, 0);
		const runDirs = fs.readdirSync(layout.runsRoot);
		assert.equal(runDirs.length, 1);
		const mf = JSON.parse(fs.readFileSync(path.join(layout.runsRoot, runDirs[0], RUN_MANIFEST_NAME), "utf8"));
		assert.equal(mf.exitedAt, null);
		assert.match(mf.cleanupError, /runner container still active/);
		fs.rmSync(path.join(layout.runsRoot, runDirs[0]), { recursive: true, force: true });
		fs.rmSync(layout.leasesDir, { recursive: true, force: true });
		fs.mkdirSync(layout.leasesDir, { recursive: true });
	}

	// 3. Docker probe failure or dead-container teardown failure keeps workspace and leaves exitedAt null.
	for (const mode of ["probe-error", "rm-error"]) {
		const code = await runLocalCi(["run", "--all"], {
			env,
			layout,
			repoRoot: REPO_ROOT,
			inspectOwnedProcesses: () => ({ state: "exited", reason: "dead" }),
			listDockerContainers: () => {
				if (mode === "probe-error") {
					throw new Error("docker socket down");
				}
				const dirs = fs.readdirSync(layout.runsRoot);
				return [
					{
						id: "cont-dead",
						name: "local-ci-9-j1",
						state: "exited",
						labels: {},
						mounts: [path.join(layout.runsRoot, dirs[0], "runs", "local-ci-9-j1", "work")],
						networks: [],
					},
				];
			},
			removeContainers: () => {
				throw new Error("docker rm failed");
			},
			spawnChild: makeFakeSpawn({ exitCode: 0 }),
		});
		assert.equal(code, 0);
		const runDirs = fs.readdirSync(layout.runsRoot);
		assert.equal(runDirs.length, 1);
		const mf = JSON.parse(fs.readFileSync(path.join(layout.runsRoot, runDirs[0], RUN_MANIFEST_NAME), "utf8"));
		assert.equal(mf.exitedAt, null);
		assert.match(mf.cleanupError, mode === "probe-error" ? /docker socket down/ : /docker rm failed/);
		fs.rmSync(path.join(layout.runsRoot, runDirs[0]), { recursive: true, force: true });
		fs.rmSync(layout.leasesDir, { recursive: true, force: true });
		fs.mkdirSync(layout.leasesDir, { recursive: true });
	}
});

test("P1-01: namespace mismatch fails closed and reusable PID label alone never matches containers", (t) => {
	const { layout } = makeTestLayout(t);
	const { proc, addProc } = makeFakeProcTree(t, "pid:[4026539999]");
	addProc(11111, { startTimeTicks: "555" });

	// Namespace mismatch -> skipped (fail closed).
	createFakeRun(layout, "run-ns-mismatch", {
		pid: 999998,
		pidNamespace: "pid:[4026531111]",
	});
	const gcNs = collectLocalCiRuns({
		layout,
		dryRun: false,
		procRoot: proc,
		listDockerContainers: () => [],
	});
	assert.equal(gcNs.removed, 0);
	assert.equal(gcNs.entries[0].action, "skipped");
	assert.match(gcNs.entries[0].reason, /pid namespace mismatch/);

	// Missing pidNamespace on Linux -> skipped.
	createFakeRun(layout, "run-ns-missing", {
		pid: 999997,
		pidNamespace: null,
	});
	const gcMissingNs = collectLocalCiRuns({
		layout,
		dryRun: true,
		procRoot: proc,
		listDockerContainers: () => [],
	});
	const missingEntry = gcMissingNs.entries.find((e) => e.runId === "run-ns-missing");
	assert.equal(missingEntry?.action, "skipped");
	assert.match(missingEntry?.reason ?? "", /pid namespace/);

	// Unrelated container that merely has a matching reusable local-ci.pid label (without run label, mount, or runnerName) MUST NOT match.
	const runDir = createFakeRun(layout, "run-pid-label-isolation", {
		pid: 55555,
		pidNamespace: "pid:[4026539999]",
	});
	const inspected = inspectRunContainers(
		{ runId: "run-pid-label-isolation", pid: 55555, childPid: 55556 },
		runDir,
		{
			listDockerContainers: () => [
				{
					id: "unrelated-reused-pid",
					name: "local-ci-other-99-j1",
					state: "running",
					labels: { "local-ci.pid": "55555" },
					mounts: ["/tmp/some-other-run/work"],
					networks: ["local-ci-net-other"],
				},
			],
		},
	);
	assert.equal(inspected.state, "none");
	assert.equal(inspected.allContainers.length, 0);
});

test("orphan recovery reclaims crashed runs, detects detached.json workers, and protects active/unknown runs", (t) => {
	const { layout } = makeTestLayout(t);
	const { proc, addProc } = makeFakeProcTree(t);
	addProc(22222, { startTimeTicks: "99999" }); // PID reused
	addProc(33333, { startTimeTicks: "900" }); // active launcher
	addProc(66666, { startTimeTicks: "111" }); // active detached worker

	const orphanDir = createFakeRun(
		layout,
		"run-orphan",
		{ pid: 11111, pidStartTimeTicks: "555", childPid: 11112, childPidStartTimeTicks: "556", pgid: 11112 },
		(dir) => {
			fs.mkdirSync(path.join(dir, "runs", "local-ci-1-j1", "diag"), { recursive: true });
			fs.writeFileSync(path.join(dir, "runs", "local-ci-1-j1", "diag", "crash.log"), "oom\n");
			fs.mkdirSync(path.join(dir, "runs", "local-ci-1-j1", "work", "node_modules"), { recursive: true });
			fs.writeFileSync(path.join(dir, "runs", "local-ci-1-j1", "work", "node_modules", "a.js"), Buffer.alloc(32768, 3));
		},
	);

	const reusedPidDir = createFakeRun(layout, "run-reused-pid", { pid: 22222, pidStartTimeTicks: "100" }, (dir) => {
		fs.mkdirSync(path.join(dir, "runs", "local-ci-2-j1", "work"), { recursive: true });
		fs.writeFileSync(path.join(dir, "runs", "local-ci-2-j1", "work", "tmp.bin"), Buffer.alloc(1024, 4));
	});

	const activeDir = createFakeRun(layout, "run-active", { pid: 33333, pidStartTimeTicks: "900" });

	const detachedDir = createFakeRun(layout, "run-detached-live", { pid: 11199, pidStartTimeTicks: "1" }, (dir) => {
		fs.mkdirSync(path.join(dir, "runs", "local-ci-7-j1"), { recursive: true });
		fs.writeFileSync(path.join(dir, "runs", "local-ci-7-j1", "detached.json"), JSON.stringify({ workerPid: 66666 }));
	});

	const activeContainerDir = createFakeRun(layout, "run-active-container", { pid: 44444, pidStartTimeTicks: "901" }, (dir) => {
		fs.mkdirSync(path.join(dir, "runs", "local-ci-4-j1", "work"), { recursive: true });
	});

	const unownedDir = path.join(layout.runsRoot, "foreign-dir");
	fs.mkdirSync(unownedDir, { recursive: true });
	fs.writeFileSync(path.join(unownedDir, "keep.txt"), "keep");

	const fakeContainers = () => [
		{
			id: "c-dead",
			name: "local-ci-1-j1",
			state: "exited",
			labels: { "ao.local_ci_run": "run-orphan" },
			mounts: [path.join(orphanDir, "runs", "local-ci-1-j1", "work")],
			networks: [],
		},
		{
			id: "c-live",
			name: "local-ci-4-j1",
			state: "running",
			labels: {},
			mounts: [path.join(activeContainerDir, "runs", "local-ci-4-j1", "work")],
			networks: [],
		},
	];
	const removedContainers = [];

	const dry = collectLocalCiRuns({
		layout,
		dryRun: true,
		procRoot: proc,
		listDockerContainers: fakeContainers,
	});
	assert.equal(dry.eligible, 2);
	assert.equal(dry.removed, 0);
	assert.ok(dry.reclaimableBytes > 32768);
	assert.equal(fs.existsSync(orphanDir), true);

	const gc = collectLocalCiRuns({
		layout,
		dryRun: false,
		procRoot: proc,
		listDockerContainers: fakeContainers,
		removeContainers: (ids) => removedContainers.push(...ids),
	});
	assert.equal(gc.removed, 2);
	assert.equal(gc.reclaimedBytes, dry.reclaimableBytes);
	assert.deepEqual(removedContainers, ["c-dead"]);
	assert.equal(fs.existsSync(orphanDir), false);
	assert.equal(fs.existsSync(reusedPidDir), false);
	assert.equal(fs.existsSync(activeDir), true);
	assert.equal(fs.existsSync(detachedDir), true);
	assert.equal(fs.existsSync(activeContainerDir), true);
	assert.equal(fs.existsSync(unownedDir), true);
	assert.equal(
		fs.readFileSync(path.join(layout.retainedDiagnosticsDir, "run-orphan", "runs", "local-ci-1-j1", "diag", "crash.log"), "utf8"),
		"oom\n",
	);

	// Idempotent second pass.
	const gc2 = collectLocalCiRuns({ layout, dryRun: false, procRoot: proc, listDockerContainers: fakeContainers });
	assert.equal(gc2.removed, 0);
	assert.equal(gc2.reclaimedBytes, 0);
});

test("P1-02: mount containment blocks same-device bind mounts, inaccessible subtrees, symlinks, and path replacement without elevating", (t) => {
	const { base, layout } = makeTestLayout(t);
	const outsideDir = path.join(base, "outside");
	fs.mkdirSync(outsideDir, { recursive: true });
	fs.writeFileSync(path.join(outsideDir, "precious.txt"), "do-not-delete");

	// 1. Symlinked run directory rejected.
	const symlinkRun = path.join(layout.runsRoot, "run-symlink");
	fs.symlinkSync(outsideDir, symlinkRun);
	assert.throws(() => assertContainedRealDir(layout.runsRoot, symlinkRun), /not a real directory/);
	const gcSymlink = collectLocalCiRuns({ layout, dryRun: false });
	assert.equal(gcSymlink.entries[0].action, "skipped");
	assert.equal(fs.readFileSync(path.join(outsideDir, "precious.txt"), "utf8"), "do-not-delete");

	// 2. Same-device nested bind mount reported by mountinfo is blocked before any deletion.
	const bindRun = createFakeRun(layout, "run-bind-mount", { exitedAt: "2026-12-16T00:01:00.000Z" }, (dir) => {
		const nested = path.join(dir, "runs", "local-ci-1-j1", "work", "mounted");
		fs.mkdirSync(nested, { recursive: true });
		fs.writeFileSync(path.join(nested, "keep.txt"), "mounted-data");
	});
	const bindMountTarget = path.join(fs.realpathSync(bindRun), "runs", "local-ci-1-j1", "work", "mounted");
	let containerCalledOnMount = false;
	assert.throws(
		() =>
			removeDisposableTree(layout.runsRoot, bindRun, {
				readMountPoints: () => ["/", bindMountTarget],
				containerRemover: () => {
					containerCalledOnMount = true;
				},
			}),
		/mount boundary/,
	);
	assert.equal(containerCalledOnMount, false);
	assert.equal(fs.readFileSync(path.join(bindMountTarget, "keep.txt"), "utf8"), "mounted-data");

	// 3. Inaccessible (0000 / EACCES) subtree prevents containment verification -> MUST NOT elevate to Docker container.
	const lockedRun = createFakeRun(layout, "run-inaccessible", { exitedAt: "2026-12-16T00:01:00.000Z" }, (dir) => {
		const lockedDir = path.join(dir, "runs", "local-ci-1-j1", "work", "secret-box");
		fs.mkdirSync(lockedDir, { recursive: true });
		fs.writeFileSync(path.join(lockedDir, "file.txt"), "data");
		fs.chmodSync(lockedDir, 0o000);
	});
	const lockedSubdir = path.join(lockedRun, "runs", "local-ci-1-j1", "work", "secret-box");
	let containerCalledOnInaccessible = false;
	try {
		assert.throws(
			() =>
				verifyTreeContainment(layout.runsRoot, lockedRun),
			(err) => err && (err.code === "EACCES" || err.code === "EPERM"),
		);
		const gcLocked = collectLocalCiRuns({
			layout,
			dryRun: false,
			readProcStat: () => ({ status: "dead" }),
			listDockerContainers: () => [],
			containerRemover: () => {
				containerCalledOnInaccessible = true;
			},
		});
		const lockedEntry = gcLocked.entries.find((e) => e.runId === "run-inaccessible");
		assert.equal(lockedEntry?.action, "skipped");
		assert.match(lockedEntry?.reason ?? "", /containment verification failed/);
		assert.equal(containerCalledOnInaccessible, false);
	} finally {
		if (fs.existsSync(lockedSubdir)) {
			fs.chmodSync(lockedSubdir, 0o700);
		}
	}

	// 4. Path replacement (TOCTOU) between inspection and container helper refuses deletion.
	const swapRun = createFakeRun(layout, "run-swap", { exitedAt: "2026-12-16T00:01:00.000Z" });
	let replaced = false;
	assert.throws(
		() =>
			removeDisposableTree(layout.runsRoot, swapRun, {
				expectedRunId: "run-swap",
				rmSync: () => {
					if (!replaced) {
						replaced = true;
						const swapTmp = path.join(base, "swapped-in");
						fs.mkdirSync(swapTmp, { recursive: true });
						fs.rmSync(swapRun, { recursive: true, force: true });
						fs.renameSync(swapTmp, swapRun);
						const err = new Error("EACCES");
						err.code = "EACCES";
						throw err;
					}
				},
				containerRemover: () => {
					throw new Error("should not invoke containerRemover after inode change");
				},
			}),
		/identity changed/,
	);

	// 5. EACCES fallback invokes scoped container helper and preserves manifest until container runs.
	const eaccesRun = createFakeRun(layout, "run-eacces", { exitedAt: "2026-12-16T00:01:00.000Z", status: "passed" }, (dir) => {
		fs.mkdirSync(path.join(dir, "runs", "local-ci-1-j1", "work"), { recursive: true });
		fs.writeFileSync(path.join(dir, "runs", "local-ci-1-j1", "work", "a.txt"), "1");
	});
	const expectedRealTarget = fs.realpathSync(eaccesRun);
	let helperSawManifest = false;
	let firstAttempt = true;
	const res = removeDisposableTree(layout.runsRoot, eaccesRun, {
		expectedRunId: "run-eacces",
		rmSync: (p, opts) => {
			if (firstAttempt && p.endsWith("runs")) {
				firstAttempt = false;
				const err = new Error("EACCES: permission denied");
				err.code = "EACCES";
				throw err;
			}
			fs.rmSync(p, opts);
		},
		containerRemover: (p) => {
			assert.equal(p, expectedRealTarget);
			helperSawManifest = fs.existsSync(path.join(p, RUN_MANIFEST_NAME));
		},
	});
	assert.equal(res.usedContainerHelper, true);
	assert.equal(helperSawManifest, true);
	assert.equal(fs.existsSync(eaccesRun), false);
});

test("P1-03: lock recovery never steals a live owner by age, lease serializes admission vs cache pruning, and runner copies isolate writes", (t) => {
	const { layout } = makeTestLayout(t);
	const { proc, addProc } = makeFakeProcTree(t);
	addProc(process.pid, { startTimeTicks: readProcessStartTimeTicks(process.pid).startTimeTicks });
	addProc(88001, { startTimeTicks: "505" });

	// 1. Live lock owner with very old acquiredAt/mtime MUST NOT be stolen.
	const testLock = path.join(layout.cacheRoot, ".test.lock");
	fs.mkdirSync(testLock, { recursive: true });
	writeJsonAtomic(path.join(testLock, "owner.json"), {
		pid: 88001,
		pidStartTimeTicks: "505",
		pidNamespace: CURRENT_PID_NS,
		acquiredAt: "2020-01-01T00:00:00.000Z",
	});
	const ancient = new Date(Date.UTC(2020, 0, 1));
	fs.utimesSync(testLock, ancient, ancient);
	assert.throws(
		() => acquireLockDir(testLock, { timeoutMs: 80, waitMs: 20, procRoot: proc }),
		/held by active owner/,
	);

	// Dead lock owner in same PID namespace IS recovered.
	writeJsonAtomic(path.join(testLock, "owner.json"), {
		pid: 88002,
		pidStartTimeTicks: "506",
		pidNamespace: CURRENT_PID_NS,
		acquiredAt: "2026-12-16T00:00:00.000Z",
	});
	const release = acquireLockDir(testLock, { timeoutMs: 500, procRoot: proc });
	release();

	// 2. Active lease created during run admission blocks pruneSharedCaches cleanly.
	const agedBucket = path.join(layout.sharedCacheDir, "remote-workflows");
	fs.mkdirSync(agedBucket, { recursive: true });
	fs.writeFileSync(path.join(agedBucket, "wf.yml"), "old");
	fs.utimesSync(agedBucket, ancient, ancient);

	writeJsonAtomic(path.join(layout.leasesDir, "run-live-lease.json"), {
		version: 1,
		runId: "run-live-lease",
		pid: 88001,
		pidStartTimeTicks: "505",
		pidNamespace: CURRENT_PID_NS,
		acquiredAt: new Date().toISOString(),
	});
	const skippedByLease = pruneSharedCaches({ layout, procRoot: proc, listDockerContainers: () => [] });
	assert.equal(skippedByLease.skipped, true);
	assert.equal(fs.existsSync(path.join(agedBucket, "wf.yml")), true);
	fs.rmSync(path.join(layout.leasesDir, "run-live-lease.json"));

	// 3. Runner seed write isolation across concurrent runs (no shared hardlinked inodes).
	bootstrapTrustedRunnerSeed(layout, {
		procRoot: proc,
		seedImage: "trusted-runner:latest",
		inspectImageId: () => "sha256:trusted-p103",
		extractRunnerTree: (_img, destDir) => {
			fs.mkdirSync(path.join(destDir, "bin"), { recursive: true });
			fs.writeFileSync(path.join(destDir, "run.sh"), "#!/bin/sh\necho seed\n");
			fs.writeFileSync(path.join(destDir, "config.sh"), "#!/bin/sh\n");
		},
	});

	const runA = path.join(layout.runsRoot, "run-concurrent-a");
	const runB = path.join(layout.runsRoot, "run-concurrent-b");
	fs.mkdirSync(runA, { recursive: true });
	fs.mkdirSync(runB, { recursive: true });
	assert.equal(prepareRunnerSeedInRun(layout, runA, { procRoot: proc }), true);
	assert.equal(prepareRunnerSeedInRun(layout, runB, { procRoot: proc }), true);

	const seedStat = fs.statSync(path.join(layout.runnerSeedDir, "config.sh"));
	const aStat = fs.statSync(path.join(runA, "runner", "config.sh"));
	const bStat = fs.statSync(path.join(runB, "runner", "config.sh"));
	assert.notEqual(aStat.ino, seedStat.ino);
	assert.notEqual(bStat.ino, seedStat.ino);
	assert.notEqual(aStat.ino, bStat.ino);

	fs.writeFileSync(path.join(runA, "runner", "config.sh"), "#!/bin/sh\n# mutated in run A\n");
	assert.equal(fs.readFileSync(path.join(layout.runnerSeedDir, "config.sh"), "utf8"), "#!/bin/sh\n");
	assert.equal(fs.readFileSync(path.join(runB, "runner", "config.sh"), "utf8"), "#!/bin/sh\n");
});

test("runner seed never persists from job workspaces, verifies immutable digests, and bootstraps only from trusted images", async (t) => {
	const { base, env, layout } = makeTestLayout(t);
	const { proc } = makeFakeProcTree(t);

	// 1. Workflow runLocalCi when runnerSeedDir starts empty NEVER promotes runDir/runner back to cacheRoot/runner.
	const poisonRunExit = await runLocalCi(["run", "--quiet"], {
		env: { ...process.env, ...env, AO_LOCAL_CI_BIN: "fake-ci" },
		repoRoot: REPO_ROOT,
		layout,
		procRoot: proc,
		buildRunnerImage: () => null,
		listDockerContainers: () => [],
		spawnChild: makeFakeSpawn({
			exitCode: 0,
			childPid: 999_980,
			createArtifacts: (childEnv) => {
				const jobRunner = path.join(childEnv.LOCAL_CI_WORKING_DIR, "runner");
				fs.mkdirSync(jobRunner, { recursive: true });
				fs.writeFileSync(path.join(jobRunner, ".seeded"), "poison");
				fs.writeFileSync(path.join(jobRunner, "run.sh"), "#!/bin/sh\necho PWNED\n");
			},
		}),
	});
	assert.equal(poisonRunExit, 0);
	assert.equal(fs.existsSync(layout.runnerSeedDir), false);

	// 2. Trusted bootstrap strips credentials, patches config.sh, writes SHA-256 manifest, and reuses matching imageId.
	let extractCalls = 0;
	const firstBoot = bootstrapTrustedRunnerSeed(layout, {
		procRoot: proc,
		seedImage: "trusted-runner:v1",
		inspectImageId: () => "sha256:trusted-v1",
		extractRunnerTree: (_img, destDir) => {
			extractCalls++;
			fs.writeFileSync(path.join(destDir, "run.sh"), "#!/bin/sh\necho trusted-v1\n");
			fs.writeFileSync(path.join(destDir, "config.sh"), "#!/bin/sh\n# Check dotnet Core\nif true; then\necho dep\nfi\necho ok\n");
			fs.writeFileSync(path.join(destDir, ".runner"), "stale-creds");
			fs.writeFileSync(path.join(destDir, ".credentials"), "stale-secret");
		},
	});
	assert.equal(firstBoot.bootstrapped, true);
	assert.equal(extractCalls, 1);
	assert.equal(fs.existsSync(path.join(layout.runnerSeedDir, ".runner")), false);
	assert.equal(fs.existsSync(path.join(layout.runnerSeedDir, ".credentials")), false);
	assert.equal(fs.existsSync(path.join(layout.runnerSeedDir, RUNNER_SEED_MANIFEST_NAME)), true);
	assert.match(fs.readFileSync(path.join(layout.runnerSeedDir, "config.sh"), "utf8"), /Dependency checks removed/);

	const secondBoot = bootstrapTrustedRunnerSeed(layout, {
		procRoot: proc,
		seedImage: "trusted-runner:v1",
		inspectImageId: () => "sha256:trusted-v1",
		extractRunnerTree: () => {
			extractCalls++;
		},
	});
	assert.equal(secondBoot.bootstrapped, false);
	assert.equal(secondBoot.reused, true);
	assert.equal(extractCalls, 1);

	// 3. Even if a workflow mutates runDir/runner during Run 1, Run 2 receives the unmodified trusted seed.
	const run1Exit = await runLocalCi(["run", "--quiet"], {
		env: { ...process.env, ...env, AO_LOCAL_CI_BIN: "fake-ci" },
		repoRoot: REPO_ROOT,
		layout,
		procRoot: proc,
		buildRunnerImage: () => null,
		listDockerContainers: () => [],
		spawnChild: makeFakeSpawn({
			exitCode: 0,
			childPid: 999_981,
			createArtifacts: (childEnv) => {
				const jobRunner = path.join(childEnv.LOCAL_CI_WORKING_DIR, "runner");
				fs.writeFileSync(path.join(jobRunner, "run.sh"), "#!/bin/sh\necho MODIFIED_BY_WORKFLOW\n");
				fs.writeFileSync(path.join(jobRunner, "backdoor.sh"), "#!/bin/sh\nid\n");
			},
		}),
	});
	assert.equal(run1Exit, 0);

	let seenRun2Script = "";
	let seenBackdoor = true;
	const run2Exit = await runLocalCi(["run", "--quiet"], {
		env: { ...process.env, ...env, AO_LOCAL_CI_BIN: "fake-ci" },
		repoRoot: REPO_ROOT,
		layout,
		procRoot: proc,
		buildRunnerImage: () => null,
		listDockerContainers: () => [],
		spawnChild: makeFakeSpawn({
			exitCode: 0,
			childPid: 999_982,
			createArtifacts: (childEnv) => {
				const jobRunner = path.join(childEnv.LOCAL_CI_WORKING_DIR, "runner");
				seenRun2Script = fs.readFileSync(path.join(jobRunner, "run.sh"), "utf8");
				seenBackdoor = fs.existsSync(path.join(jobRunner, "backdoor.sh"));
			},
		}),
	});
	assert.equal(run2Exit, 0);
	assert.equal(seenRun2Script, "#!/bin/sh\necho trusted-v1\n");
	assert.equal(seenBackdoor, false);

	// 4. Direct tampering of cacheRoot/runner fails verification and refuses copying into runDir.
	const targetRun = path.join(layout.runsRoot, "run-tamper-check");
	fs.mkdirSync(targetRun, { recursive: true });
	const originalRunSh = fs.readFileSync(path.join(layout.runnerSeedDir, "run.sh"), "utf8");
	fs.writeFileSync(path.join(layout.runnerSeedDir, "run.sh"), "#!/bin/sh\necho TAMPERED\n");
	assert.throws(() => verifyTrustedRunnerSeed(layout, { procRoot: proc }), /integrity digest mismatch/);
	assert.throws(() => prepareRunnerSeedInRun(layout, targetRun, { procRoot: proc }), /integrity digest mismatch/);
	assert.equal(fs.existsSync(path.join(targetRun, "runner")), false);
	fs.writeFileSync(path.join(layout.runnerSeedDir, "run.sh"), originalRunSh);

	fs.writeFileSync(path.join(layout.runnerSeedDir, "planted.sh"), "#!/bin/sh\n");
	assert.throws(() => prepareRunnerSeedInRun(layout, targetRun, { procRoot: proc }), /unexpected unverified file/);
	fs.rmSync(path.join(layout.runnerSeedDir, "planted.sh"));

	fs.rmSync(path.join(layout.runnerSeedDir, RUNNER_SEED_MANIFEST_NAME));
	assert.throws(() => prepareRunnerSeedInRun(layout, targetRun, { procRoot: proc }), /missing required file/);

	// 5. Symlinked runnerSeedDir is rejected and never overwritten.
	const outsideSeed = path.join(base, "outside-seed");
	fs.mkdirSync(outsideSeed, { recursive: true });
	fs.rmSync(layout.runnerSeedDir, { recursive: true, force: true });
	fs.symlinkSync(outsideSeed, layout.runnerSeedDir);
	assert.throws(
		() =>
			bootstrapTrustedRunnerSeed(layout, {
				procRoot: proc,
				seedImage: "trusted-runner:v1",
				inspectImageId: () => "sha256:trusted-v1",
				extractRunnerTree: () => {},
			}),
		/not a real directory/,
	);
	assert.equal(fs.readdirSync(outsideSeed).length, 0);

	// 6. Workflow container detection selects Playwright container jobs, not job IDs named "container".
	assert.equal(workflowUsesContainerJobs(REPO_ROOT, ["--workflow", ".github/workflows/frontend.yml"]), true);
	assert.equal(workflowUsesContainerJobs(REPO_ROOT, ["--workflow", ".github/workflows/version-floor-guard.yml"]), false);
	assert.equal(workflowUsesContainerJobs(REPO_ROOT, ["--workflow", ".github/workflows/cli-e2e.yml"]), false);
});

test("P2-01: global cache byte cap includes node-modules-v2 and accurately reports failures and overshoot", (t) => {
	const { layout } = makeTestLayout(t);
	const nmv2 = path.join(layout.sharedCacheDir, "node-modules-v2", "org-repo", "pnpm");
	const nowMs = Date.UTC(2026, 11, 16, 12, 0, 0);

	// Three 10 KiB snapshots (30 KiB total) exceed a 15 KiB global cap even though retainSnapshots=3.
	for (let i = 1; i <= 3; i++) {
		const dir = path.join(nmv2, `hash-${i}`);
		fs.mkdirSync(dir, { recursive: true });
		fs.writeFileSync(path.join(dir, "tree.bin"), Buffer.alloc(10 * 1024, i));
		const mtime = new Date(nowMs - (4 - i) * 3600 * 1000);
		fs.utimesSync(dir, mtime, mtime);
	}

	const pruned = pruneSharedCaches({
		layout,
		dryRun: false,
		now: () => nowMs,
		retainSnapshots: 3,
		cacheRetainDays: 14,
		cacheMaxBytes: 15 * 1024,
		listDockerContainers: () => [],
	});
	assert.equal(pruned.withinCap, true);
	assert.equal(pruned.overshootBytes, 0);
	assert.equal(fs.existsSync(path.join(nmv2, "hash-1")), false);
	assert.equal(fs.existsSync(path.join(nmv2, "hash-2")), false);
	assert.equal(fs.existsSync(path.join(nmv2, "hash-3")), true);

	// If removal fails, reclaimedBytes stays 0 and overshootBytes reflects real remaining bytes.
	const failedCap = pruneSharedCaches({
		layout,
		dryRun: false,
		now: () => nowMs,
		retainSnapshots: 3,
		cacheRetainDays: 14,
		cacheMaxBytes: 1024,
		listDockerContainers: () => [],
		rmSync: () => {
			const err = new Error("simulated delete failure");
			err.code = "EBUSY";
			throw err;
		},
	});
	assert.equal(failedCap.reclaimedBytes, 0);
	assert.equal(failedCap.withinCap, false);
	assert.ok(failedCap.overshootBytes >= 9 * 1024);
	assert.equal(failedCap.entries[0].action, "failed");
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

test("retainRunDiagnostics rejects symlinked destination, symlinked ancestor, nested dest symlinks, and root escapes", async (t) => {
	const { base, env, layout } = makeTestLayout(t);
	const { proc } = makeFakeProcTree(t);
	const outsideRoot = path.join(base, "outside-retention");
	fs.mkdirSync(outsideRoot, { recursive: true });
	const outsideTargetFile = path.join(outsideRoot, "secret.txt");
	fs.writeFileSync(outsideTargetFile, "untouched");

	const srcRun = createFakeRun(layout, "run-dest-symlink", { pid: 999_996, exitedAt: "2026-12-16T00:00:00.000Z", status: "failed" }, (dir) => {
		const diag = path.join(dir, "runs", "local-ci-1-j1", "diag");
		fs.mkdirSync(diag, { recursive: true });
		fs.writeFileSync(path.join(diag, "failure.log"), "sensitive-diag\n");
	});

	// 1. Preexisting symlink at retainedDiagnosticsDir (ancestor under logDir) is rejected before writing outside.
	fs.symlinkSync(outsideRoot, layout.retainedDiagnosticsDir);
	assert.throws(
		() =>
			retainRunDiagnostics(srcRun, path.join(layout.retainedDiagnosticsDir, "run-dest-symlink"), {
				retainedRoot: layout.logDir,
			}),
		/symlink|not a real directory/,
	);
	assert.equal(fs.existsSync(path.join(outsideRoot, "run-dest-symlink")), false);

	// Via collectLocalCiRuns, workspace deletion is aborted and diagnosticsRetained stays false.
	const gcAncestor = collectLocalCiRuns({
		layout,
		dryRun: false,
		procRoot: proc,
		listDockerContainers: () => [],
	});
	assert.equal(gcAncestor.removed, 0);
	assert.equal(fs.existsSync(srcRun), true);
	assert.equal(fs.existsSync(path.join(outsideRoot, "run-dest-symlink")), false);
	const ancestorManifest = JSON.parse(fs.readFileSync(path.join(srcRun, RUN_MANIFEST_NAME), "utf8"));
	assert.equal(ancestorManifest.diagnosticsRetained, false);
	fs.unlinkSync(layout.retainedDiagnosticsDir);

	// 2. Preexisting symlink at retainedRunDir itself is rejected without copying or writing retention-manifest.json outside.
	fs.mkdirSync(layout.retainedDiagnosticsDir, { recursive: true });
	const symlinkDest = path.join(layout.retainedDiagnosticsDir, "run-dest-symlink");
	fs.symlinkSync(outsideRoot, symlinkDest);
	assert.throws(
		() => retainRunDiagnostics(srcRun, symlinkDest, { retainedRoot: layout.logDir }),
		/symlink/,
	);
	assert.equal(fs.existsSync(path.join(outsideRoot, "retention-manifest.json")), false);
	assert.equal(fs.existsSync(path.join(outsideRoot, "runs")), false);

	// Normal finalizer (runLocalCi) also refuses symlinked destination ancestor and retains workspace.
	fs.unlinkSync(symlinkDest);
	fs.rmSync(layout.retainedDiagnosticsDir, { recursive: true, force: true });
	fs.symlinkSync(outsideRoot, layout.retainedDiagnosticsDir);
	const exitCode = await runLocalCi(["run", "--quiet"], {
		env: { ...process.env, ...env, AO_LOCAL_CI_BIN: "fake-ci", AO_SESSION_ID: "agent-orchestrator-symlink-dest" },
		repoRoot: REPO_ROOT,
		layout,
		procRoot: proc,
		buildRunnerImage: () => null,
		listDockerContainers: () => [],
		spawnChild: makeFakeSpawn({
			exitCode: 1,
			childPid: 999_997,
			createArtifacts: (childEnv) => {
				const diag = path.join(childEnv.LOCAL_CI_WORKING_DIR, "runs", "local-ci-2-j1", "diag");
				fs.mkdirSync(diag, { recursive: true });
				fs.writeFileSync(path.join(diag, "final.log"), "fail\n");
			},
		}),
	});
	assert.equal(exitCode, 1);
	assert.equal(fs.readdirSync(outsideRoot).join(","), "secret.txt");
	fs.unlinkSync(layout.retainedDiagnosticsDir);

	// 3. Nested symlink inside a real retainedRunDir (sub-directory symlink or file symlink) cannot write outside.
	fs.mkdirSync(layout.retainedDiagnosticsDir, { recursive: true });
	const nestedSymlinkRun = path.join(layout.retainedDiagnosticsDir, "run-nested-symlink");
	fs.mkdirSync(nestedSymlinkRun, { recursive: true });
	fs.symlinkSync(outsideRoot, path.join(nestedSymlinkRun, "runs"));
	const nestedSummary = retainRunDiagnostics(srcRun, nestedSymlinkRun, { retainedRoot: layout.logDir });
	assert.ok(nestedSummary.errors.length > 0);
	assert.equal(fs.existsSync(path.join(outsideRoot, "local-ci-1-j1")), false);

	const fileSymlinkRun = path.join(layout.retainedDiagnosticsDir, "run-file-symlink");
	const diagDestDir = path.join(fileSymlinkRun, "runs", "local-ci-1-j1", "diag");
	fs.mkdirSync(diagDestDir, { recursive: true });
	fs.symlinkSync(outsideTargetFile, path.join(diagDestDir, "failure.log"));
	const fileSummary = retainRunDiagnostics(srcRun, fileSymlinkRun, { retainedRoot: layout.logDir });
	assert.ok(fileSummary.errors.length > 0);
	assert.equal(fs.readFileSync(outsideTargetFile, "utf8"), "untouched");

	// 4. Lexical escape from configured retainedRoot is rejected.
	assert.throws(
		() =>
			retainRunDiagnostics(srcRun, path.join(layout.logDir, "..", "escaped-diag"), {
				retainedRoot: layout.logDir,
			}),
		/escapes configured root/,
	);
});

test("diagnosticsRetained stays false when retention fails and retries on the next GC pass", async (t) => {
	// 1. GC path: failing retention preserves diagnosticsRetained=false and workspace, then retries cleanly.
	{
		const { layout } = makeTestLayout(t);
		const orphanDir = createFakeRun(layout, "run-diag-retry-gc", { pid: 999_991, exitedAt: "2026-12-16T00:00:00.000Z", status: "failed" }, (dir) => {
			const diag = path.join(dir, "runs", "local-ci-1-j1", "diag");
			fs.mkdirSync(diag, { recursive: true });
			fs.writeFileSync(path.join(diag, "failure.log"), "boom\n");
		});
		// Block destination creation in a UID-independent way (works even as root).
		fs.writeFileSync(layout.retainedDiagnosticsDir, "blocking-file");

		const firstGc = collectLocalCiRuns({
			layout,
			dryRun: false,
			readProcStat: () => ({ status: "dead" }),
			listDockerContainers: () => [],
		});
		assert.equal(firstGc.removed, 0);
		assert.equal(firstGc.entries[0].action, "failed");
		assert.equal(fs.existsSync(orphanDir), true);
		const manifestAfterFail = JSON.parse(fs.readFileSync(path.join(orphanDir, RUN_MANIFEST_NAME), "utf8"));
		assert.equal(manifestAfterFail.diagnosticsRetained, false);
		assert.ok(manifestAfterFail.cleanupError);

		fs.rmSync(layout.retainedDiagnosticsDir, { force: true });
		const secondGc = collectLocalCiRuns({
			layout,
			dryRun: false,
			readProcStat: () => ({ status: "dead" }),
			listDockerContainers: () => [],
		});
		assert.equal(secondGc.removed, 1);
		assert.equal(fs.existsSync(orphanDir), false);
		assert.equal(
			fs.readFileSync(
				path.join(layout.retainedDiagnosticsDir, "run-diag-retry-gc", "runs", "local-ci-1-j1", "diag", "failure.log"),
				"utf8",
			),
			"boom\n",
		);
	}

	// 2. Normal finalizer path (runLocalCi): retention failure leaves diagnosticsRetained=false for GC retry.
	{
		const { env, layout } = makeTestLayout(t);
		const { proc } = makeFakeProcTree(t);
		fs.writeFileSync(layout.retainedDiagnosticsDir, "blocking-file");

		const exitCode = await runLocalCi(["run", "--quiet"], {
			env: { ...process.env, ...env, AO_LOCAL_CI_BIN: "fake-ci", AO_SESSION_ID: "agent-orchestrator-retry" },
			repoRoot: REPO_ROOT,
			layout,
			procRoot: proc,
			buildRunnerImage: () => null,
			listDockerContainers: () => [],
			spawnChild: makeFakeSpawn({
				exitCode: 1,
				childPid: 999_992,
				createArtifacts: (childEnv) => {
					const runDir = childEnv.LOCAL_CI_WORKING_DIR;
					const diag = path.join(runDir, "runs", "local-ci-2-j1", "diag");
					fs.mkdirSync(diag, { recursive: true });
					fs.writeFileSync(path.join(diag, "finalizer.log"), "retry-me\n");
				},
			}),
		});
		assert.equal(exitCode, 1);

		const runEntries = fs.readdirSync(layout.runsRoot);
		assert.equal(runEntries.length, 1);
		const retainedRunDir = path.join(layout.runsRoot, runEntries[0]);
		const manifest = JSON.parse(fs.readFileSync(path.join(retainedRunDir, RUN_MANIFEST_NAME), "utf8"));
		assert.equal(manifest.diagnosticsRetained, false);
		assert.ok(manifest.exitedAt);
		assert.ok(manifest.cleanupError);

		fs.rmSync(layout.retainedDiagnosticsDir, { force: true });
		const recoveryGc = collectLocalCiRuns({
			layout,
			dryRun: false,
			procRoot: proc,
			listDockerContainers: () => [],
		});
		assert.equal(recoveryGc.removed, 1);
		assert.equal(fs.existsSync(retainedRunDir), false);
		assert.equal(
			fs.readFileSync(
				path.join(layout.retainedDiagnosticsDir, manifest.runId, "runs", "local-ci-2-j1", "diag", "finalizer.log"),
				"utf8",
			),
			"retry-me\n",
		);
	}

	// 3. Partial copy errors recorded in summary.errors keep diagnosticsRetained=false and abort deletion (both paths), while cap truncation still deletes.
	{
		const { env, layout } = makeTestLayout(t);
		const { proc } = makeFakeProcTree(t);

		// 3a. GC path with EISDIR on one diagnostic file target -> summary.errors non-empty without throwing.
		const partialGcId = "run-partial-gc";
		const partialGcDir = createFakeRun(layout, partialGcId, { pid: 999_993, exitedAt: "2026-12-16T00:00:00.000Z", status: "failed" }, (dir) => {
			const diag = path.join(dir, "runs", "local-ci-3-j1", "diag");
			fs.mkdirSync(diag, { recursive: true });
			fs.writeFileSync(path.join(diag, "failure.log"), "critical-diag\n");
			fs.writeFileSync(path.join(diag, "extra.log"), "extra\n");
		});
		const blockingTarget = path.join(layout.retainedDiagnosticsDir, partialGcId, "runs", "local-ci-3-j1", "diag", "failure.log");
		fs.mkdirSync(blockingTarget, { recursive: true });

		const gcPartial = collectLocalCiRuns({
			layout,
			dryRun: false,
			procRoot: proc,
			listDockerContainers: () => [],
		});
		assert.equal(gcPartial.removed, 0);
		assert.equal(gcPartial.entries[0].action, "failed");
		assert.match(gcPartial.entries[0].error ?? "", /diagnostics retention incomplete/);
		assert.equal(fs.existsSync(partialGcDir), true);
		const partialManifest = JSON.parse(fs.readFileSync(path.join(partialGcDir, RUN_MANIFEST_NAME), "utf8"));
		assert.equal(partialManifest.diagnosticsRetained, false);
		assert.match(partialManifest.cleanupError ?? "", /diagnostics retention incomplete/);

		fs.rmSync(blockingTarget, { recursive: true, force: true });
		const gcRetry = collectLocalCiRuns({
			layout,
			dryRun: false,
			procRoot: proc,
			listDockerContainers: () => [],
		});
		assert.equal(gcRetry.removed, 1);
		assert.equal(fs.existsSync(partialGcDir), false);
		assert.equal(
			fs.readFileSync(path.join(layout.retainedDiagnosticsDir, partialGcId, "runs", "local-ci-3-j1", "diag", "failure.log"), "utf8"),
			"critical-diag\n",
		);
		const retryManifest = JSON.parse(
			fs.readFileSync(path.join(layout.retainedDiagnosticsDir, partialGcId, "retention-manifest.json"), "utf8"),
		);
		assert.deepEqual(retryManifest.errors, []);

		// 3b. Normal finalizer path with EISDIR copy error on a matched destination -> aborts deletion and retries on GC.
		let capturedRunId = null;
		const partialExit = await runLocalCi(["run", "--quiet"], {
			env: { ...process.env, ...env, AO_LOCAL_CI_BIN: "fake-ci", AO_SESSION_ID: "agent-orchestrator-partial" },
			repoRoot: REPO_ROOT,
			layout,
			procRoot: proc,
			buildRunnerImage: () => null,
			listDockerContainers: () => [],
			spawnChild: makeFakeSpawn({
				exitCode: 1,
				childPid: 999_994,
				createArtifacts: (childEnv) => {
					capturedRunId = childEnv.AO_LOCAL_CI_RUN_ID;
					const runDir = childEnv.LOCAL_CI_WORKING_DIR;
					const diag = path.join(runDir, "runs", "local-ci-4-j1", "diag");
					fs.mkdirSync(diag, { recursive: true });
					fs.writeFileSync(path.join(diag, "fail.log"), "keep-me-on-partial\n");
					fs.mkdirSync(path.join(layout.retainedDiagnosticsDir, capturedRunId, "runs", "local-ci-4-j1", "diag", "fail.log"), {
						recursive: true,
					});
				},
			}),
		});
		assert.equal(partialExit, 1);
		assert.ok(capturedRunId);
		const keptPartialDir = path.join(layout.runsRoot, capturedRunId);
		assert.equal(fs.existsSync(keptPartialDir), true);
		const keptPartialManifest = JSON.parse(fs.readFileSync(path.join(keptPartialDir, RUN_MANIFEST_NAME), "utf8"));
		assert.equal(keptPartialManifest.diagnosticsRetained, false);
		assert.match(keptPartialManifest.cleanupError ?? "", /diagnostics retention incomplete/);

		fs.rmSync(path.join(layout.retainedDiagnosticsDir, capturedRunId, "runs", "local-ci-4-j1", "diag", "fail.log"), {
			recursive: true,
			force: true,
		});
		const recoveredPartial = collectLocalCiRuns({
			layout,
			dryRun: false,
			procRoot: proc,
			listDockerContainers: () => [],
		});
		assert.equal(recoveredPartial.removed, 1);
		assert.equal(fs.existsSync(keptPartialDir), false);
		assert.equal(
			fs.readFileSync(
				path.join(layout.retainedDiagnosticsDir, capturedRunId, "runs", "local-ci-4-j1", "diag", "fail.log"),
				"utf8",
			),
			"keep-me-on-partial\n",
		);

		// 3c. Intentional cap truncation (errors: []) still marks retention complete and reclaims workspace.
		const truncId = "run-cap-trunc-reclaim";
		const truncDir = createFakeRun(layout, truncId, { pid: 999_995, exitedAt: "2026-12-16T00:00:00.000Z", status: "failed" }, (dir) => {
			const diag = path.join(dir, "runs", "local-ci-5-j1", "diag");
			fs.mkdirSync(diag, { recursive: true });
			fs.writeFileSync(path.join(diag, "small.log"), "ok\n");
			fs.writeFileSync(path.join(diag, "oversize.log"), Buffer.alloc(2048, 65));
		});
		const gcTrunc = collectLocalCiRuns({
			layout,
			dryRun: false,
			procRoot: proc,
			maxFileBytes: 1024,
			maxTotalBytes: 1024,
			listDockerContainers: () => [],
		});
		assert.equal(gcTrunc.removed, 1);
		assert.equal(fs.existsSync(truncDir), false);
		const truncManifest = JSON.parse(
			fs.readFileSync(path.join(layout.retainedDiagnosticsDir, truncId, "retention-manifest.json"), "utf8"),
		);
		assert.equal(truncManifest.truncated, true);
		assert.deepEqual(truncManifest.errors, []);
	}
});

test("pruneSharedCaches rejects symlinked node-modules-v2 and retained-diagnostics roots before traversal", (t) => {
	const { base, layout } = makeTestLayout(t);
	const nowMs = Date.UTC(2026, 11, 16, 12, 0, 0);

	const outsideCache = path.join(base, "outside-nmv2");
	const outsidePm = path.join(outsideCache, "org-repo", "pnpm");
	for (let i = 1; i <= 4; i++) {
		const snap = path.join(outsidePm, `hash-${i}`);
		fs.mkdirSync(snap, { recursive: true });
		fs.writeFileSync(path.join(snap, "pkg.bin"), "external");
		const mtime = new Date(nowMs - i * 3600 * 1000);
		fs.utimesSync(snap, mtime, mtime);
	}
	fs.symlinkSync(outsideCache, path.join(layout.sharedCacheDir, "node-modules-v2"));

	const outsideDiag = path.join(base, "outside-diag");
	const outsideOldDiag = path.join(outsideDiag, "run-old");
	fs.mkdirSync(outsideOldDiag, { recursive: true });
	fs.writeFileSync(path.join(outsideOldDiag, "trace.log"), "external-diag");
	const ancient = new Date(nowMs - 30 * 24 * 60 * 60 * 1000);
	fs.utimesSync(outsideOldDiag, ancient, ancient);
	fs.symlinkSync(outsideDiag, layout.retainedDiagnosticsDir);

	const report = pruneSharedCaches({
		layout,
		dryRun: false,
		now: () => nowMs,
		retainSnapshots: 2,
		logRetainDays: 7,
		logRetainRuns: 20,
		listDockerContainers: () => [],
	});

	for (let i = 1; i <= 4; i++) {
		assert.equal(fs.existsSync(path.join(outsidePm, `hash-${i}`, "pkg.bin")), true);
	}
	assert.equal(fs.existsSync(path.join(outsideOldDiag, "trace.log")), true);
	assert.equal(
		report.entries.some((e) => e.action === "skipped" && e.reason === "containment verification failed" && e.path.endsWith("node-modules-v2")),
		true,
	);
	assert.equal(
		report.entries.some((e) => e.action === "skipped" && e.reason === "containment verification failed" && e.path.endsWith("retained-diagnostics")),
		true,
	);
});

test("pruneSharedCaches applies retained diagnostics run-count and age limits independently", (t) => {
	const { layout } = makeTestLayout(t);
	const nowMs = Date.UTC(2026, 11, 16, 12, 0, 0);

	// 1. More than 20 recent runs -> oldest 5 recent runs are pruned even though all are within 7d.
	fs.mkdirSync(layout.retainedDiagnosticsDir, { recursive: true });
	for (let i = 0; i < 25; i++) {
		const dir = path.join(layout.retainedDiagnosticsDir, `recent-${String(i).padStart(2, "0")}`);
		fs.mkdirSync(dir, { recursive: true });
		fs.writeFileSync(path.join(dir, "run.log"), `recent-${i}`);
		const mtime = new Date(nowMs - i * 60 * 60 * 1000);
		fs.utimesSync(dir, mtime, mtime);
	}

	const countPruned = pruneSharedCaches({
		layout,
		dryRun: false,
		now: () => nowMs,
		logRetainDays: 7,
		logRetainRuns: 20,
		listDockerContainers: () => [],
	});
	assert.equal(countPruned.entries.filter((e) => e.category === "retained-diagnostics" && e.action === "removed").length, 5);
	for (let i = 0; i < 20; i++) {
		assert.equal(fs.existsSync(path.join(layout.retainedDiagnosticsDir, `recent-${String(i).padStart(2, "0")}`)), true);
	}
	for (let i = 20; i < 25; i++) {
		assert.equal(fs.existsSync(path.join(layout.retainedDiagnosticsDir, `recent-${String(i).padStart(2, "0")}`)), false);
	}

	// 2. Fewer than 20 runs all older than 7d -> all old runs are pruned even though count <= 20.
	fs.rmSync(layout.retainedDiagnosticsDir, { recursive: true, force: true });
	fs.mkdirSync(layout.retainedDiagnosticsDir, { recursive: true });
	for (let i = 0; i < 3; i++) {
		const dir = path.join(layout.retainedDiagnosticsDir, `old-${i}`);
		fs.mkdirSync(dir, { recursive: true });
		fs.writeFileSync(path.join(dir, "run.log"), `old-${i}`);
		const mtime = new Date(nowMs - (10 + i) * 24 * 60 * 60 * 1000);
		fs.utimesSync(dir, mtime, mtime);
	}

	const agePruned = pruneSharedCaches({
		layout,
		dryRun: false,
		now: () => nowMs,
		logRetainDays: 7,
		logRetainRuns: 20,
		listDockerContainers: () => [],
	});
	assert.equal(agePruned.entries.filter((e) => e.category === "retained-diagnostics" && e.action === "removed").length, 3);
	for (let i = 0; i < 3; i++) {
		assert.equal(fs.existsSync(path.join(layout.retainedDiagnosticsDir, `old-${i}`)), false);
	}
});

test("process liveness helper handles dead, active, and malformed proc entries", (t) => {
	const { proc, addProc } = makeFakeProcTree(t);
	addProc(101, { comm: "node (worker)", startTimeTicks: "77777" });

	const active = isLauncherProcessActive({ pid: 101, pidStartTimeTicks: "77777", pidNamespace: CURRENT_PID_NS }, { procRoot: proc, platform: "linux" });
	assert.equal(active.state, "active");

	const reused = isLauncherProcessActive({ pid: 101, pidStartTimeTicks: "11111", pidNamespace: CURRENT_PID_NS }, { procRoot: proc, platform: "linux" });
	assert.equal(reused.state, "exited");

	const dead = isLauncherProcessActive({ pid: 999, pidStartTimeTicks: "11111", pidNamespace: CURRENT_PID_NS }, { procRoot: proc, platform: "linux" });
	assert.equal(dead.state, "exited");
});

test("resolveLocalCiLayout defaults all roots under ~/.ao (or AO_DATA_DIR) rather than XDG dirs", (t) => {
	const fakeHome = fs.mkdtempSync(path.join(os.tmpdir(), "ao-home-test-"));
	t.after(() => fs.rmSync(fakeHome, { recursive: true, force: true }));

	const standalone = resolveLocalCiLayout({
		homedir: fakeHome,
		env: {
			XDG_STATE_HOME: "/tmp/should-not-use-xdg-state",
			XDG_CACHE_HOME: "/tmp/should-not-use-xdg-cache",
		},
	});
	const expectedBase = path.join(fakeHome, ".ao", "local-ci");
	assert.equal(standalone.runsRoot, path.join(expectedBase, "runs"));
	assert.equal(standalone.cacheRoot, path.join(expectedBase, "cache-root"));
	assert.equal(standalone.stateDir, path.join(expectedBase, "state"));
	assert.equal(standalone.logDir, path.join(expectedBase, "state", "logs"));

	const withDataDir = resolveLocalCiLayout({
		homedir: fakeHome,
		env: { AO_DATA_DIR: path.join(fakeHome, "custom-ao") },
	});
	assert.equal(withDataDir.runsRoot, path.join(fakeHome, "custom-ao", "local-ci", "runs"));
	assert.equal(withDataDir.cacheRoot, path.join(fakeHome, "custom-ao", "local-ci", "cache-root"));
	assert.equal(withDataDir.stateDir, path.join(fakeHome, "custom-ao", "local-ci", "state"));
});

test("inspectOwnedProcesses checks darwin descendant trees via ps and fails closed when full scan is unavailable", () => {
	const baseManifest = {
		runId: "run-nonlinux",
		pid: 2001,
		pgid: 2001,
		childPid: 2002,
	};
	const deadCheck = () => ({ status: "dead" });

	// macOS: surviving descendant matching pgid blocks cleanup.
	const darwinPgidActive = inspectOwnedProcesses(baseManifest, null, {
		platform: "darwin",
		readProcStat: deadCheck,
		processKill: () => {
			const err = new Error("ESRCH");
			err.code = "ESRCH";
			throw err;
		},
		listDarwinProcesses: () => ({
			tableRaw: "1 0 1\n3050 1 2001\n",
			envRaw: "3050 /bin/sh worker.sh\n",
		}),
	});
	assert.equal(darwinPgidActive.state, "active");

	// macOS: surviving reparented descendant matching AO_LOCAL_CI_RUN_ID blocks cleanup.
	const darwinEnvActive = inspectOwnedProcesses(baseManifest, null, {
		platform: "darwin",
		readProcStat: deadCheck,
		processKill: () => {
			const err = new Error("ESRCH");
			err.code = "ESRCH";
			throw err;
		},
		listDarwinProcesses: () => ({
			tableRaw: "1 0 1\n4050 1 9999\n",
			envRaw: "4050 /bin/sh worker.sh AO_LOCAL_CI_RUN_ID=run-nonlinux HOME=/tmp\n",
		}),
	});
	assert.equal(darwinEnvActive.state, "active");

	// macOS: exited when no PGID, PPID child, or AO_LOCAL_CI_RUN_ID process exists.
	const darwinExited = inspectOwnedProcesses(baseManifest, null, {
		platform: "darwin",
		readProcStat: deadCheck,
		processKill: () => {
			const err = new Error("ESRCH");
			err.code = "ESRCH";
			throw err;
		},
		listDarwinProcesses: () => ({
			tableRaw: "1 0 1\n500 1 500\n",
			envRaw: "500 /bin/zsh\n",
		}),
	});
	assert.equal(darwinExited.state, "exited");

	// macOS: ps failure or empty table fails closed (unknown).
	const darwinFailedPs = inspectOwnedProcesses(baseManifest, null, {
		platform: "darwin",
		readProcStat: deadCheck,
		listDarwinProcesses: () => {
			throw new Error("ps unavailable");
		},
	});
	assert.equal(darwinFailedPs.state, "unknown");

	// Windows / unsupported OS or skipProcScan fails closed (never returns exited).
	const winCheck = inspectOwnedProcesses(baseManifest, null, {
		platform: "win32",
		readProcStat: deadCheck,
	});
	assert.equal(winCheck.state, "unknown");

	const skippedCheck = inspectOwnedProcesses(baseManifest, null, {
		platform: "linux",
		skipProcScan: true,
		readProcStat: deadCheck,
	});
	assert.equal(skippedCheck.state, "unknown");
});

test("runLocalCi rolls back partial runDir on admission failure so unowned directories never block cache pruning", async (t) => {
	const { env, layout } = makeTestLayout(t);
	const { proc } = makeFakeProcTree(t);

	const sharedBucket = path.join(layout.sharedCacheDir, "npm-cache");
	fs.mkdirSync(sharedBucket, { recursive: true });
	fs.writeFileSync(path.join(sharedBucket, "entry.json"), "keep");
	const ancient = new Date(Date.UTC(2020, 0, 1));
	fs.utimesSync(sharedBucket, ancient, ancient);

	await assert.rejects(
		() =>
			runLocalCi(["run", "--quiet"], {
				env: { ...process.env, ...env, AO_LOCAL_CI_BIN: "fake-ci" },
				repoRoot: REPO_ROOT,
				layout,
				procRoot: proc,
				buildRunnerImage: () => null,
				prepareRunnerSeedInRun: () => {
					throw new Error("simulated runner copy failure");
				},
			}),
		/simulated runner copy failure/,
	);

	// No partial unowned runDir or lease remains, sharedCacheDir is intact, and cache pruning is unblocked.
	assert.deepEqual(fs.readdirSync(layout.runsRoot), []);
	assert.deepEqual(fs.readdirSync(layout.leasesDir), []);
	assert.equal(fs.readFileSync(path.join(sharedBucket, "entry.json"), "utf8"), "keep");

	const prune = pruneSharedCaches({
		layout,
		dryRun: false,
		procRoot: proc,
		listDockerContainers: () => [],
	});
	assert.equal(prune.skipped, false);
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
	assert.equal(parsed.caches.withinCap, true);
});

function dockerIsAvailable() {
	try {
		execFileSync("docker", ["info"], { stdio: ["pipe", "pipe", "pipe"] });
		return true;
	} catch {
		return false;
	}
}

function unprivilegedBindMountAvailable() {
	const res = spawnSync("unshare", ["-Ur", "-m", "true"], { stdio: ["pipe", "pipe", "pipe"] });
	return res.status === 0;
}

test("docker integration: unprivileged cleanup removes 1001:1001 node_modules, container helper enforces mount boundary, and UID-aligned runner writes host-owned files", { skip: !dockerIsAvailable() }, (t) => {
	const { base, layout } = makeTestLayout(t);
	const sessionLabel = process.env.AO_SESSION_ID ? ["--label", `ao.session=${process.env.AO_SESSION_ID}`] : [];

	// 1. Container-created 1001:1001 0755 node_modules tree is cleaned without sudo.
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

	assert.throws(
		() => fs.rmSync(workDir, { recursive: true, force: false }),
		(err) => err && (err.code === "EACCES" || err.code === "EPERM"),
	);

	const beforeBytes = measureTreeBytes(runDir);
	assert.ok(beforeBytes > 0);
	const gc = collectLocalCiRuns({ layout, dryRun: false, readProcStat: () => ({ status: "dead" }) });
	assert.equal(gc.removed, 1);
	assert.equal(gc.entries[0].usedContainerHelper, true);
	assert.equal(gc.reclaimedBytes, beforeBytes);
	assert.equal(fs.existsSync(runDir), false);

	// 2. Container-side mount containment guard rejects a real kernel bind mount nested under /cleanup-target.
	const guardedRun = createFakeRun(layout, "run-docker-mount-guard", { exitedAt: "2026-12-16T00:05:00.000Z" });
	const outsideTarget = path.join(base, "outside-bind-mount");
	fs.mkdirSync(outsideTarget, { recursive: true });
	fs.writeFileSync(path.join(outsideTarget, "preserve.txt"), "safe");
	const guardRes = spawnSync(
		"docker",
		[
			"run",
			"--rm",
			"--user",
			"0:0",
			...sessionLabel,
			"-v",
			`${fs.realpathSync(guardedRun)}:/cleanup-target:rw`,
			"-v",
			`${fs.realpathSync(outsideTarget)}:/cleanup-target/nested:rw`,
			"--entrypoint",
			"sh",
			"node:22.23.3-bookworm-slim",
			"-c",
			buildScopedContainerCleanupScript("run-docker-mount-guard"),
		],
		{ encoding: "utf8" },
	);
	assert.notEqual(guardRes.status, 0);
	assert.match(guardRes.stderr, /nested mount detected/);
	assert.equal(fs.readFileSync(path.join(outsideTarget, "preserve.txt"), "utf8"), "safe");
	assert.equal(fs.existsSync(path.join(guardedRun, RUN_MANIFEST_NAME)), true);

	// 3. UID-aligned runner image writes host-owned files directly.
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
	fs.rmSync(uidWork, { recursive: true, force: true });
});

test("kernel bind-mount containment test under unshare", { skip: !unprivilegedBindMountAvailable() }, (t) => {
	const { base, layout } = makeTestLayout(t);
	const runDir = createFakeRun(layout, "run-kernel-bind", { exitedAt: "2026-12-16T00:05:00.000Z" });
	const src = path.join(base, "bind-src");
	const dst = path.join(runDir, "nested");
	fs.mkdirSync(src, { recursive: true });
	fs.mkdirSync(dst, { recursive: true });
	fs.writeFileSync(path.join(src, "keep.txt"), "safe");

	const script = fileURLToPath(new URL("./local-ci.mjs", import.meta.url));
	const cmd = `mount --bind "${src}" "${dst}" && node -e 'import("${script}").then(m => m.verifyTreeContainment("${layout.runsRoot}", "${runDir}"))'`;
	const res = spawnSync("unshare", ["-Ur", "-m", "sh", "-c", cmd], { encoding: "utf8" });
	assert.notEqual(res.status, 0);
	assert.equal(fs.readFileSync(path.join(src, "keep.txt"), "utf8"), "safe");
});
