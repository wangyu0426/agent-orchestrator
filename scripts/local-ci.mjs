#!/usr/bin/env node
import { execFileSync, spawn } from "node:child_process";
import crypto from "node:crypto";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

export const RUN_MANIFEST_NAME = ".ao-local-ci-run.json";
export const RUN_MANIFEST_VERSION = 1;
export const DEFAULT_RUN_GC_LIMIT = 64;
export const MAX_RUN_GC_LIMIT = 256;
export const DEFAULT_RETAINED_DIAG_CAP_BYTES = 32 * 1024 * 1024;
export const DEFAULT_RETAINED_FILE_CAP_BYTES = 4 * 1024 * 1024;
export const DEFAULT_CACHE_RETAIN_SNAPSHOTS = 3;
export const DEFAULT_CACHE_RETAIN_DAYS = 14;
export const DEFAULT_CACHE_MAX_BYTES = 8 * 1024 * 1024 * 1024;
export const DEFAULT_LOG_RETAIN_DAYS = 7;
export const DEFAULT_LOG_RETAIN_RUNS = 20;
const LOCK_STALE_MS = 10 * 60 * 1000;
const SCOPED_CLEANUP_IMAGE_FALLBACKS = [
	"ghcr.io/actions/actions-runner:latest",
	"node:22.23.3-bookworm-slim",
	"busybox:latest",
	"alpine:latest",
];

function resolvePositiveInt(raw, fallback) {
	if (raw === undefined || raw === null || raw === "") {
		return fallback;
	}
	const parsed = Number.parseInt(String(raw), 10);
	return Number.isFinite(parsed) && parsed > 0 ? parsed : fallback;
}

export function resolveRepoRoot(startDir = process.cwd()) {
	let current = path.resolve(startDir);
	while (true) {
		if (fs.existsSync(path.join(current, ".git"))) {
			return current;
		}
		const parent = path.dirname(current);
		if (parent === current) {
			return path.resolve(startDir);
		}
		current = parent;
	}
}

/**
 * Resolve isolated Local CI directories:
 * - disposable per-run workspaces (`runsRoot`)
 * - shared reusable caches and runner seed (`cacheRoot`)
 * - retained logs, run results, and bounded diagnostics (`stateDir`, `logDir`)
 *
 * Intentionally distinct from `~/.cache/go-build` (Go's GOCACHE) and from
 * generic per-session `$TMPDIR` (`AO_TEMP_ROOT/session-*`).
 */
export function resolveLocalCiLayout(options = {}) {
	const env = options.env ?? process.env;
	const homedir = options.homedir ?? os.homedir();
	const explicitRoot = env.AO_LOCAL_CI_ROOT?.trim();
	const aoDataDir = env.AO_DATA_DIR?.trim();
	const xdgCache = env.XDG_CACHE_HOME?.trim() || path.join(homedir, ".cache");
	const xdgState = env.XDG_STATE_HOME?.trim() || path.join(homedir, ".local", "state");

	let defaultBase;
	if (explicitRoot) {
		defaultBase = path.resolve(explicitRoot);
	} else if (aoDataDir) {
		defaultBase = path.join(path.resolve(aoDataDir), "local-ci");
	} else {
		defaultBase = path.join(xdgState, "ao-local-ci");
	}

	const runsRoot = env.AO_LOCAL_CI_RUNS_DIR?.trim()
		? path.resolve(env.AO_LOCAL_CI_RUNS_DIR.trim())
		: path.join(defaultBase, "runs");

	const cacheRoot = env.AO_LOCAL_CI_CACHE_DIR?.trim()
		? path.resolve(env.AO_LOCAL_CI_CACHE_DIR.trim())
		: explicitRoot || aoDataDir
			? path.join(defaultBase, "cache-root")
			: path.join(xdgCache, "ao-local-ci");

	const stateDir = env.LOCAL_CI_STATE_DIR?.trim()
		? path.resolve(env.LOCAL_CI_STATE_DIR.trim())
		: explicitRoot || aoDataDir
			? path.join(defaultBase, "state")
			: path.join(xdgState, "local-ci");

	const logDir = env.LOCAL_CI_LOG_DIR?.trim()
		? path.resolve(env.LOCAL_CI_LOG_DIR.trim())
		: path.join(stateDir, "logs");

	return {
		runsRoot,
		cacheRoot,
		sharedCacheDir: path.join(cacheRoot, "cache"),
		runnerSeedDir: path.join(cacheRoot, "runner"),
		runnerLockDir: path.join(cacheRoot, ".runner-seed.lock"),
		stateDir,
		logDir,
		retainedDiagnosticsDir: path.join(logDir, "retained-diagnostics"),
	};
}

function isSubPath(rootReal, candidateReal) {
	const rel = path.relative(rootReal, candidateReal);
	return rel !== "" && rel !== "." && !rel.startsWith(".." + path.sep) && rel !== ".." && !path.isAbsolute(rel);
}

/**
 * Verify targetDir is a real directory strictly contained inside rootDir,
 * has no symlink components at rootDir or targetDir, and stays on the same
 * filesystem device (never crosses mount boundaries).
 */
export function assertContainedRealDir(rootDir, targetDir) {
	const rootStat = fs.lstatSync(rootDir);
	if (!rootStat.isDirectory() || rootStat.isSymbolicLink()) {
		throw new Error(`local-ci root is not a real directory: ${rootDir}`);
	}
	const targetStat = fs.lstatSync(targetDir);
	if (!targetStat.isDirectory() || targetStat.isSymbolicLink()) {
		throw new Error(`target path is not a real directory: ${targetDir}`);
	}
	if (rootStat.dev !== targetStat.dev) {
		throw new Error(`refusing to cross mount boundary: ${targetDir}`);
	}
	const rootReal = fs.realpathSync(rootDir);
	const targetReal = fs.realpathSync(targetDir);
	if (!isSubPath(rootReal, targetReal)) {
		throw new Error(`target path escapes owned root: ${targetDir}`);
	}
	return { rootReal, targetReal, rootStat, targetStat };
}

/**
 * Walk a directory tree without following symlinks and reject cross-mount paths.
 */
export function measureTreeBytes(rootDir, options = {}) {
	const rootStat = fs.lstatSync(rootDir);
	if (rootStat.isSymbolicLink()) {
		throw new Error(`refusing symlink root: ${rootDir}`);
	}
	const rootDev = options.rootDev ?? rootStat.dev;
	if (rootStat.dev !== rootDev) {
		throw new Error(`refusing cross-mount root: ${rootDir}`);
	}
	if (!rootStat.isDirectory()) {
		return rootStat.size;
	}
	let total = 0;
	const stack = [rootDir];
	while (stack.length > 0) {
		const current = stack.pop();
		let entries;
		try {
			entries = fs.readdirSync(current, { withFileTypes: true });
		} catch (err) {
			if (isPermissionDeniedError(err) && current !== rootDir) {
				continue;
			}
			throw err;
		}
		for (const entry of entries) {
			const full = path.join(current, entry.name);
			let st;
			try {
				st = fs.lstatSync(full);
			} catch (err) {
				if (isPermissionDeniedError(err)) {
					continue;
				}
				throw err;
			}
			if (st.dev !== rootDev) {
				throw new Error(`entry crosses mount boundary: ${full}`);
			}
			if (st.isSymbolicLink()) {
				total += st.size;
				continue;
			}
			if (st.isDirectory()) {
				stack.push(full);
			} else {
				total += st.size;
			}
		}
	}
	return total;
}

export function writeJsonAtomic(filePath, payload, mode = 0o600) {
	fs.mkdirSync(path.dirname(filePath), { recursive: true, mode: 0o700 });
	const tmp = `${filePath}.${process.pid}.${Date.now()}.tmp`;
	fs.writeFileSync(tmp, JSON.stringify(payload, null, 2) + "\n", { mode });
	fs.renameSync(tmp, filePath);
}

export function readProcessStartTimeTicks(pid, options = {}) {
	const procRoot = options.procRoot ?? "/proc";
	const platform = options.platform ?? process.platform;
	if (platform !== "linux") {
		return { status: "unsupported" };
	}
	const statPath = path.join(procRoot, String(pid), "stat");
	try {
		const raw = fs.readFileSync(statPath, "utf8");
		const closeParen = raw.lastIndexOf(")");
		if (closeParen === -1) {
			return { status: "unknown", reason: "malformed /proc stat entry" };
		}
		// Fields after ") " start at field 3 (state); starttime is field 22 -> index 19.
		const fields = raw.slice(closeParen + 2).trim().split(/\s+/);
		const startTimeTicks = fields[19];
		if (!startTimeTicks || !/^\d+$/.test(startTimeTicks)) {
			return { status: "unknown", reason: "missing starttime in /proc stat" };
		}
		return { status: "alive", startTimeTicks };
	} catch (err) {
		if (err && (err.code === "ENOENT" || err.code === "ESRCH")) {
			return { status: "dead" };
		}
		return { status: "unknown", reason: err?.message ?? String(err) };
	}
}

function checkSinglePidActive(pid, startTimeTicks, label, options = {}) {
	const procInfo = (options.readProcStat ?? readProcessStartTimeTicks)(pid, options);
	if (procInfo.status === "dead") {
		return { state: "exited", reason: `${label} pid is absent` };
	}
	if (procInfo.status === "unknown") {
		return { state: "unknown", reason: procInfo.reason || `${label} liveness is unknown` };
	}
	if (procInfo.status === "alive") {
		if (startTimeTicks && procInfo.startTimeTicks !== startTimeTicks) {
			return { state: "exited", reason: `${label} pid was reused by another process` };
		}
		return { state: "active", reason: `${label} process is still running` };
	}

	// Non-Linux fallback: signal 0 liveness check.
	const killFn = options.processKill ?? ((targetPid, sig) => process.kill(targetPid, sig));
	try {
		killFn(pid, 0);
		return { state: "active", reason: `${label} process responded to signal 0` };
	} catch (err) {
		if (err && err.code === "ESRCH") {
			return { state: "exited", reason: `${label} pid is absent` };
		}
		if (err && err.code === "EPERM") {
			return { state: "active", reason: `${label} process exists (EPERM)` };
		}
		return { state: "unknown", reason: err?.message ?? String(err) };
	}
}

export function isLauncherProcessActive(manifest, options = {}) {
	const pid = manifest?.pid;
	if (!Number.isInteger(pid) || pid <= 0) {
		return { state: "unknown", reason: "manifest missing valid launcher pid" };
	}
	const launcherCheck = checkSinglePidActive(pid, manifest.pidStartTimeTicks, "launcher", options);
	if (launcherCheck.state !== "exited") {
		return launcherCheck;
	}
	if (Number.isInteger(manifest?.childPid) && manifest.childPid > 0) {
		const childCheck = checkSinglePidActive(manifest.childPid, manifest.childPidStartTimeTicks, "runner child", options);
		if (childCheck.state !== "exited") {
			return childCheck;
		}
	}
	return launcherCheck;
}

export function defaultListDockerContainers(options = {}) {
	const statusFilter = options.runningOnly ? ["--filter", "status=running"] : [];
	const out = execFileSync(
		"docker",
		[
			"ps",
			...(options.runningOnly ? [] : ["-a"]),
			...statusFilter,
			"--format",
			'{{.ID}}\t{{.Names}}\t{{.State}}\t{{.Label "local-ci.pid"}}\t{{.Label "ao.local_ci_run"}}',
		],
		{ encoding: "utf8", stdio: ["pipe", "pipe", "pipe"] },
	);
	return out
		.split("\n")
		.map((line) => line.trim())
		.filter(Boolean)
		.map((line) => {
			const [id, name, state, pidLabel, runLabel] = line.split("\t");
			return {
				id: id || "",
				name: name || "",
				state: (state || "").toLowerCase(),
				pidLabel: pidLabel || "",
				runLabel: runLabel || "",
			};
		});
}

export function inspectRunContainers(manifest, options = {}) {
	const listContainers = options.listDockerContainers ?? defaultListDockerContainers;
	let containers;
	try {
		containers = listContainers({ runningOnly: false });
	} catch (err) {
		return {
			state: "unknown",
			activeContainers: [],
			allContainers: [],
			reason: `docker probe failed: ${err?.message ?? String(err)}`,
		};
	}
	const pidSet = new Set([manifest.pid, manifest.childPid].filter((p) => Number.isInteger(p) && p > 0).map(String));
	const runId = String(manifest.runId ?? "");
	const matching = containers.filter(
		(c) =>
			(runId && c.runLabel === runId) ||
			(c.pidLabel && pidSet.has(c.pidLabel) && (c.name.startsWith("local-ci-") || c.name.startsWith("agent-ci-"))),
	);
	const active = matching.filter((c) => c.state === "running" || c.state === "restarting" || c.state === "paused");
	if (active.length > 0) {
		return {
			state: "active",
			activeContainers: active,
			allContainers: matching,
			reason: `runner container still active (${active.map((c) => c.name || c.id).join(", ")})`,
		};
	}
	return {
		state: "none",
		activeContainers: [],
		allContainers: matching,
		reason: "no active runner containers found",
	};
}

export function readRunManifest(runDir) {
	const dirStat = fs.lstatSync(runDir);
	if (!dirStat.isDirectory() || dirStat.isSymbolicLink()) {
		return { ok: false, reason: "entry is not a real directory" };
	}
	const manifestPath = path.join(runDir, RUN_MANIFEST_NAME);
	let mfStat;
	try {
		mfStat = fs.lstatSync(manifestPath);
	} catch (err) {
		if (err && err.code === "ENOENT") {
			return { ok: false, reason: "missing ownership manifest" };
		}
		return { ok: false, reason: `inspect ownership manifest: ${err.message}` };
	}
	if (!mfStat.isFile() || mfStat.isSymbolicLink() || mfStat.dev !== dirStat.dev) {
		return { ok: false, reason: "ownership manifest is not a regular file on same device" };
	}
	let parsed;
	try {
		parsed = JSON.parse(fs.readFileSync(manifestPath, "utf8"));
	} catch (err) {
		return { ok: false, reason: `invalid ownership manifest JSON: ${err.message}` };
	}
	if (
		!parsed ||
		parsed.version !== RUN_MANIFEST_VERSION ||
		typeof parsed.runId !== "string" ||
		parsed.runId !== path.basename(runDir) ||
		typeof parsed.createdAt !== "string" ||
		Number.isNaN(Date.parse(parsed.createdAt))
	) {
		return { ok: false, reason: "ownership manifest identity or version mismatch" };
	}
	return { ok: true, manifest: parsed, manifestPath };
}

/**
 * Evaluate whether a run directory can be safely reclaimed.
 * Fails closed whenever process or container liveness is active or unknown.
 */
export function evaluateRunEligibility(runDir, manifest, options = {}) {
	const procCheck = isLauncherProcessActive(manifest, options);
	if (procCheck.state === "active") {
		return { eligible: false, reason: procCheck.reason };
	}
	if (procCheck.state === "unknown") {
		return { eligible: false, reason: procCheck.reason };
	}

	const containerCheck = inspectRunContainers(manifest, options);
	if (containerCheck.state === "active") {
		return { eligible: false, reason: containerCheck.reason, containers: containerCheck.allContainers };
	}
	if (containerCheck.state === "unknown") {
		// If the launcher durably recorded its own exit after child cleanup,
		// avoid leaking forever only when no container check is needed? No: fail closed
		// when Docker cannot confirm no stray runner container survived unless skipped by policy.
		if (!manifest.exitedAt) {
			return { eligible: false, reason: containerCheck.reason };
		}
	}

	if (manifest.exitedAt) {
		return {
			eligible: true,
			reason: `confirmed exited (${manifest.status || "finished"})`,
			containers: containerCheck.allContainers,
		};
	}
	return {
		eligible: true,
		reason: "confirmed dead launcher and no active runner containers",
		containers: containerCheck.allContainers,
	};
}

function shouldRetainDiagnosticRelPath(relPath) {
	const norm = relPath.split(path.sep).join("/");
	if (norm === RUN_MANIFEST_NAME) {
		return true;
	}
	if (/^runs\/run-[^/]+\/run-state\.json$/.test(norm)) {
		return true;
	}
	if (/^runs\/(?:local-ci|agent-ci)-[^/]+\/diag(?:\/|$)/.test(norm)) {
		return true;
	}
	if (/^runs\/(?:local-ci|agent-ci)-[^/]+\/work\/.+\/(?:test-results|playwright-report)(?:\/|$)/.test(norm)) {
		return true;
	}
	return false;
}

/**
 * Copy bounded diagnostic artifacts out of a disposable run workspace BEFORE
 * removing the workspace. Never follows symlinks and never crosses mount points.
 */
export function retainRunDiagnostics(runDir, retainedRunDir, options = {}) {
	const maxTotalBytes = options.maxTotalBytes ?? DEFAULT_RETAINED_DIAG_CAP_BYTES;
	const maxFileBytes = options.maxFileBytes ?? DEFAULT_RETAINED_FILE_CAP_BYTES;
	const summary = {
		retainedFiles: 0,
		retainedBytes: 0,
		truncated: false,
		files: [],
		errors: [],
	};
	if (!fs.existsSync(runDir)) {
		return summary;
	}
	const rootStat = fs.lstatSync(runDir);
	if (!rootStat.isDirectory() || rootStat.isSymbolicLink()) {
		return summary;
	}
	const rootDev = rootStat.dev;
	const candidates = [];
	const stack = [runDir];
	while (stack.length > 0) {
		const current = stack.pop();
		let entries;
		try {
			entries = fs.readdirSync(current, { withFileTypes: true });
		} catch (err) {
			summary.errors.push(`${current}: ${err.message}`);
			continue;
		}
		for (const entry of entries) {
			const full = path.join(current, entry.name);
			let st;
			try {
				st = fs.lstatSync(full);
			} catch (err) {
				summary.errors.push(`${full}: ${err.message}`);
				continue;
			}
			if (st.isSymbolicLink() || st.dev !== rootDev) {
				continue;
			}
			const rel = path.relative(runDir, full);
			if (st.isDirectory()) {
				// Avoid descending into huge node_modules unless matching diag/test-results.
				if (entry.name === "node_modules" || entry.name === ".git" || entry.name === "cache" || entry.name === "runner") {
					continue;
				}
				stack.push(full);
			} else if (st.isFile() && shouldRetainDiagnosticRelPath(rel)) {
				candidates.push({ full, rel, size: st.size });
			}
		}
	}

	if (candidates.length === 0) {
		return summary;
	}
	candidates.sort((a, b) => a.rel.localeCompare(b.rel));
	fs.mkdirSync(retainedRunDir, { recursive: true, mode: 0o700 });
	const retainedReal = fs.realpathSync(retainedRunDir);

	for (const item of candidates) {
		if (item.size > maxFileBytes || summary.retainedBytes + item.size > maxTotalBytes) {
			summary.truncated = true;
			continue;
		}
		const dest = path.join(retainedRunDir, item.rel);
		fs.mkdirSync(path.dirname(dest), { recursive: true, mode: 0o700 });
		const destDirReal = fs.realpathSync(path.dirname(dest));
		if (destDirReal !== retainedReal && !isSubPath(retainedReal, destDirReal)) {
			summary.errors.push(`escaped diagnostic target: ${dest}`);
			continue;
		}
		try {
			fs.copyFileSync(item.full, dest);
			summary.retainedFiles++;
			summary.retainedBytes += item.size;
			summary.files.push(item.rel);
		} catch (err) {
			summary.errors.push(`copy ${item.rel}: ${err.message}`);
		}
	}

	writeJsonAtomic(path.join(retainedRunDir, "retention-manifest.json"), {
		retainedAt: new Date().toISOString(),
		sourceRunDir: runDir,
		retainedFiles: summary.retainedFiles,
		retainedBytes: summary.retainedBytes,
		truncated: summary.truncated,
		files: summary.files,
		errors: summary.errors,
	});
	return summary;
}

export function selectScopedCleanupImage(options = {}) {
	const inspectImage =
		options.inspectImage ??
		((image) => {
			execFileSync("docker", ["image", "inspect", image], { stdio: ["pipe", "pipe", "pipe"] });
		});
	for (const candidate of SCOPED_CLEANUP_IMAGE_FALLBACKS) {
		try {
			inspectImage(candidate);
			return candidate;
		} catch {
			// Try next locally available image.
		}
	}
	return SCOPED_CLEANUP_IMAGE_FALLBACKS[0];
}

export function defaultContainerTreeRemover(targetRealDir, options = {}) {
	const image = selectScopedCleanupImage(options);
	const env = options.env ?? process.env;
	const labelArgs = env.AO_SESSION_ID ? ["--label", `ao.session=${env.AO_SESSION_ID}`] : [];
	execFileSync(
		"docker",
		[
			"run",
			"--rm",
			"--user",
			"0:0",
			...labelArgs,
			"-v",
			`${targetRealDir}:/cleanup-target:rw`,
			"--entrypoint",
			"sh",
			image,
			"-c",
			"find /cleanup-target -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +",
		],
		{ stdio: ["pipe", "pipe", "pipe"] },
	);
}

function isPermissionDeniedError(err) {
	return Boolean(err && (err.code === "EACCES" || err.code === "EPERM"));
}

/**
 * Path-contained, symlink-safe, mount-safe removal for disposable workspaces.
 * Attempts unprivileged host removal first; falls back to a strictly scoped
 * container mount only on EACCES/EPERM (never sudo, never broad chmod/chown).
 */
export function removeDisposableTree(runsRoot, targetDir, options = {}) {
	const { targetReal } = assertContainedRealDir(runsRoot, targetDir);
	const rmSync = options.rmSync ?? fs.rmSync;
	try {
		rmSync(targetReal, { recursive: true, force: true });
		return { removed: true, usedContainerHelper: false };
	} catch (err) {
		if (!isPermissionDeniedError(err)) {
			throw err;
		}
		const containerRemover = options.containerRemover ?? defaultContainerTreeRemover;
		containerRemover(targetReal, options);
		rmSync(targetReal, { recursive: true, force: true });
		return { removed: true, usedContainerHelper: true };
	}
}

function removeDeadRunContainers(containers, options = {}) {
	if (!containers || containers.length === 0) {
		return;
	}
	const rmContainers =
		options.removeContainers ??
		((ids) => {
			execFileSync("docker", ["rm", "-f", ...ids], { stdio: ["pipe", "pipe", "pipe"] });
		});
	const ids = containers.map((c) => c.id || c.name).filter(Boolean);
	if (ids.length > 0) {
		try {
			rmContainers(ids);
		} catch {
			// Best-effort container cleanup for already-dead runs.
		}
	}
}

/**
 * Bounded orphan recovery & read-only dry-run inventory over runsRoot.
 */
export function collectLocalCiRuns(options = {}) {
	const layout = options.layout ?? resolveLocalCiLayout(options);
	const dryRun = Boolean(options.dryRun);
	const limit = Math.min(MAX_RUN_GC_LIMIT, resolvePositiveInt(options.limit, DEFAULT_RUN_GC_LIMIT));
	const result = {
		root: layout.runsRoot,
		dryRun,
		scanned: 0,
		eligible: 0,
		removed: 0,
		reclaimableBytes: 0,
		reclaimedBytes: 0,
		more: false,
		entries: [],
	};

	if (!fs.existsSync(layout.runsRoot)) {
		return result;
	}
	const rootStat = fs.lstatSync(layout.runsRoot);
	if (!rootStat.isDirectory() || rootStat.isSymbolicLink()) {
		result.entries.push({
			path: layout.runsRoot,
			category: "run-root",
			action: "failed",
			reason: "runs root is not a real directory",
			bytes: 0,
		});
		return result;
	}

	const dirEntries = fs
		.readdirSync(layout.runsRoot, { withFileTypes: true })
		.filter((e) => !e.name.startsWith("."))
		.sort((a, b) => a.name.localeCompare(b.name));
	const selected = dirEntries.slice(0, limit);
	result.more = dirEntries.length > selected.length;

	for (const entry of selected) {
		result.scanned++;
		const runDir = path.join(layout.runsRoot, entry.name);
		try {
			assertContainedRealDir(layout.runsRoot, runDir);
		} catch (err) {
			result.entries.push({
				runId: entry.name,
				path: runDir,
				category: "run-workspace",
				action: "skipped",
				reason: "unsafe path or mount boundary",
				bytes: 0,
				error: err.message,
			});
			continue;
		}

		const mf = readRunManifest(runDir);
		if (!mf.ok) {
			result.entries.push({
				runId: entry.name,
				path: runDir,
				category: "run-workspace",
				action: "skipped",
				reason: mf.reason,
				bytes: 0,
			});
			continue;
		}

		const eligibility = evaluateRunEligibility(runDir, mf.manifest, options);
		if (!eligibility.eligible) {
			result.entries.push({
				runId: mf.manifest.runId,
				path: runDir,
				category: "run-workspace",
				action: "skipped",
				reason: eligibility.reason,
				bytes: 0,
			});
			continue;
		}

		let bytes = 0;
		try {
			bytes = measureTreeBytes(runDir, { rootDev: rootStat.dev });
		} catch (err) {
			result.entries.push({
				runId: mf.manifest.runId,
				path: runDir,
				category: "run-workspace",
				action: "skipped",
				reason: "cannot measure directory safely",
				bytes: 0,
				error: err.message,
			});
			continue;
		}

		result.eligible++;
		result.reclaimableBytes += bytes;
		if (dryRun) {
			result.entries.push({
				runId: mf.manifest.runId,
				path: runDir,
				category: "run-workspace",
				action: "would_remove",
				reason: eligibility.reason,
				bytes,
			});
			continue;
		}

		try {
			if (!mf.manifest.diagnosticsRetained) {
				retainRunDiagnostics(runDir, path.join(layout.retainedDiagnosticsDir, mf.manifest.runId), options);
			}
			removeDeadRunContainers(eligibility.containers, options);
			const removal = removeDisposableTree(layout.runsRoot, runDir, options);
			result.removed++;
			result.reclaimedBytes += bytes;
			result.entries.push({
				runId: mf.manifest.runId,
				path: runDir,
				category: "run-workspace",
				action: "removed",
				reason: eligibility.reason,
				usedContainerHelper: removal.usedContainerHelper,
				bytes,
			});
		} catch (err) {
			try {
				mf.manifest.cleanupError = err.message;
				writeJsonAtomic(mf.manifestPath, mf.manifest);
			} catch {
				// Best-effort error recording on manifest.
			}
			result.entries.push({
				runId: mf.manifest.runId,
				path: runDir,
				category: "run-workspace",
				action: "failed",
				reason: "cleanup failed",
				bytes,
				error: err.message,
			});
		}
	}

	return result;
}

function hasAnyActiveOrUnknownRun(layout, options = {}) {
	if (!fs.existsSync(layout.runsRoot)) {
		return false;
	}
	const entries = fs.readdirSync(layout.runsRoot, { withFileTypes: true }).filter((e) => !e.name.startsWith("."));
	for (const entry of entries) {
		const runDir = path.join(layout.runsRoot, entry.name);
		try {
			assertContainedRealDir(layout.runsRoot, runDir);
		} catch {
			continue;
		}
		const mf = readRunManifest(runDir);
		if (!mf.ok) {
			// Unknown directory without valid manifest -> fail closed for shared cache pruning.
			return true;
		}
		const elig = evaluateRunEligibility(runDir, mf.manifest, options);
		if (!elig.eligible) {
			return true;
		}
	}
	return false;
}

/**
 * Bounded retention for Local CI shared caches (`cache/`) and retained diagnostics/logs.
 * Distinct from `~/.cache/go-build` (GOCACHE), which is never modified.
 */
export function pruneSharedCaches(options = {}) {
	const env = options.env ?? process.env;
	const layout = options.layout ?? resolveLocalCiLayout(options);
	const dryRun = Boolean(options.dryRun);
	const nowMs = options.now ? options.now() : Date.now();
	const retainSnapshots = resolvePositiveInt(
		options.retainSnapshots ?? env.LOCAL_CI_CACHE_RETAIN_SNAPSHOTS,
		DEFAULT_CACHE_RETAIN_SNAPSHOTS,
	);
	const cacheRetainDays = resolvePositiveInt(
		options.cacheRetainDays ?? env.LOCAL_CI_CACHE_RETAIN_DAYS,
		DEFAULT_CACHE_RETAIN_DAYS,
	);
	const cacheMaxBytes = resolvePositiveInt(
		options.cacheMaxBytes ?? env.LOCAL_CI_CACHE_MAX_BYTES,
		DEFAULT_CACHE_MAX_BYTES,
	);
	const logRetainDays = resolvePositiveInt(
		options.logRetainDays ?? env.LOCAL_CI_LOG_RETAIN_DAYS,
		DEFAULT_LOG_RETAIN_DAYS,
	);
	const logRetainRuns = resolvePositiveInt(
		options.logRetainRuns ?? env.LOCAL_CI_LOG_RETAIN_RUNS,
		DEFAULT_LOG_RETAIN_RUNS,
	);

	const report = {
		cacheRoot: layout.cacheRoot,
		logDir: layout.logDir,
		goBuildCacheSeparate: true,
		dryRun,
		skipped: false,
		skipReason: "",
		totalCacheBytesBefore: 0,
		reclaimableBytes: 0,
		reclaimedBytes: 0,
		entries: [],
	};

	if (fs.existsSync(layout.sharedCacheDir)) {
		try {
			report.totalCacheBytesBefore = measureTreeBytes(layout.sharedCacheDir);
		} catch {
			report.totalCacheBytesBefore = 0;
		}
	}

	if (hasAnyActiveOrUnknownRun(layout, options)) {
		report.skipped = true;
		report.skipReason = "active or indeterminate local-ci run in progress";
		return report;
	}

	const removeCacheEntry = (rootParent, entryPath, category, reason) => {
		let bytes = 0;
		try {
			bytes = measureTreeBytes(entryPath);
		} catch (err) {
			report.entries.push({ path: entryPath, category, action: "skipped", reason: "cannot measure safely", bytes: 0, error: err.message });
			return 0;
		}
		report.reclaimableBytes += bytes;
		if (dryRun) {
			report.entries.push({ path: entryPath, category, action: "would_remove", reason, bytes });
			return bytes;
		}
		try {
			removeDisposableTree(rootParent, entryPath, options);
			report.reclaimedBytes += bytes;
			report.entries.push({ path: entryPath, category, action: "removed", reason, bytes });
			return bytes;
		} catch (err) {
			report.entries.push({ path: entryPath, category, action: "failed", reason, bytes, error: err.message });
			return 0;
		}
	};

	// 1. Prune old node-modules-v2 lockfile snapshots per repoSlug/packageManager.
	const nmv2Root = path.join(layout.sharedCacheDir, "node-modules-v2");
	if (fs.existsSync(nmv2Root)) {
		for (const repoEntry of fs.readdirSync(nmv2Root, { withFileTypes: true })) {
			if (!repoEntry.isDirectory()) {
				continue;
			}
			const repoDir = path.join(nmv2Root, repoEntry.name);
			for (const pmEntry of fs.readdirSync(repoDir, { withFileTypes: true })) {
				if (!pmEntry.isDirectory()) {
					continue;
				}
				const pmDir = path.join(repoDir, pmEntry.name);
				const completeSnapshots = [];
				for (const item of fs.readdirSync(pmDir, { withFileTypes: true })) {
					if (!item.isDirectory()) {
						continue;
					}
					const full = path.join(pmDir, item.name);
					const st = fs.lstatSync(full);
					if (st.isSymbolicLink()) {
						continue;
					}
					if (item.name.includes(".staging-") || item.name.endsWith(".publish-lock")) {
						if (nowMs - st.mtimeMs > 24 * 60 * 60 * 1000) {
							removeCacheEntry(pmDir, full, "cache-staging", "abandoned staging/lock entry older than 24h");
						}
						continue;
					}
					completeSnapshots.push({ full, mtimeMs: st.mtimeMs });
				}
				completeSnapshots.sort((a, b) => b.mtimeMs - a.mtimeMs);
				for (const stale of completeSnapshots.slice(retainSnapshots)) {
					removeCacheEntry(pmDir, stale.full, "cache-snapshot", `exceeds retain count (${retainSnapshots})`);
				}
			}
		}
	}

	// 2. Prune aged sub-caches (remote-workflows, dtu, npm-cache, playwright, toolcache)
	// when older than cacheRetainDays OR if total cache exceeds cacheMaxBytes.
	const cutoffMs = nowMs - cacheRetainDays * 24 * 60 * 60 * 1000;
	const cacheBuckets = [];
	if (fs.existsSync(layout.sharedCacheDir)) {
		for (const bucket of fs.readdirSync(layout.sharedCacheDir, { withFileTypes: true })) {
			if (!bucket.isDirectory() || bucket.name === "node-modules-v2") {
				continue;
			}
			const bucketPath = path.join(layout.sharedCacheDir, bucket.name);
			const st = fs.lstatSync(bucketPath);
			if (st.isSymbolicLink()) {
				continue;
			}
			if (st.mtimeMs < cutoffMs) {
				removeCacheEntry(layout.sharedCacheDir, bucketPath, "shared-cache", `older than ${cacheRetainDays}d retention`);
			} else {
				try {
					cacheBuckets.push({
						path: bucketPath,
						mtimeMs: st.mtimeMs,
						bytes: measureTreeBytes(bucketPath),
					});
				} catch {
					// Ignore unreadable bucket for size estimation.
				}
			}
		}
	}

	let remainingBytes = report.totalCacheBytesBefore - report.reclaimableBytes;
	if (remainingBytes > cacheMaxBytes) {
		cacheBuckets.sort((a, b) => a.mtimeMs - b.mtimeMs);
		for (const bucket of cacheBuckets) {
			if (remainingBytes <= cacheMaxBytes) {
				break;
			}
			const reclaimed = removeCacheEntry(
				layout.sharedCacheDir,
				bucket.path,
				"shared-cache",
				`shared cache exceeds max cap (${cacheMaxBytes} bytes)`,
			);
			remainingBytes -= reclaimed;
		}
	}

	// 3. Prune retained diagnostics beyond logRetainRuns and logRetainDays.
	if (fs.existsSync(layout.retainedDiagnosticsDir)) {
		const diagCutoff = nowMs - logRetainDays * 24 * 60 * 60 * 1000;
		const diagRuns = fs
			.readdirSync(layout.retainedDiagnosticsDir, { withFileTypes: true })
			.filter((e) => e.isDirectory())
			.map((e) => {
				const full = path.join(layout.retainedDiagnosticsDir, e.name);
				return { full, mtimeMs: fs.lstatSync(full).mtimeMs };
			})
			.sort((a, b) => b.mtimeMs - a.mtimeMs);
		diagRuns.forEach((entry, idx) => {
			if (idx >= logRetainRuns && entry.mtimeMs < diagCutoff) {
				removeCacheEntry(
					layout.retainedDiagnosticsDir,
					entry.full,
					"retained-diagnostics",
					`exceeds retained diagnostics policy (${logRetainRuns} runs / ${logRetainDays}d)`,
				);
			}
		});
	}

	return report;
}

function acquireLockDir(lockDir, timeoutMs = 60_000) {
	fs.mkdirSync(path.dirname(lockDir), { recursive: true, mode: 0o700 });
	const deadline = Date.now() + timeoutMs;
	while (true) {
		try {
			fs.mkdirSync(lockDir, { mode: 0o700 });
			writeJsonAtomic(path.join(lockDir, "owner.json"), {
				pid: process.pid,
				createdAt: Date.now(),
			});
			return () => {
				fs.rmSync(lockDir, { recursive: true, force: true });
			};
		} catch (err) {
			if (err.code !== "EEXIST") {
				throw err;
			}
			let stale = false;
			try {
				const st = fs.lstatSync(lockDir);
				stale = Date.now() - st.mtimeMs > LOCK_STALE_MS;
			} catch {
				stale = false;
			}
			if (stale) {
				fs.rmSync(lockDir, { recursive: true, force: true });
				continue;
			}
			if (Date.now() >= deadline) {
				throw new Error(`Timed out waiting for lock: ${lockDir}`);
			}
			Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 100);
		}
	}
}

function prepareRunnerSeedInRun(layout, runDir) {
	const targetRunner = path.join(runDir, "runner");
	const release = acquireLockDir(layout.runnerLockDir);
	try {
		const seededMarker = path.join(layout.runnerSeedDir, ".seeded");
		const runSh = path.join(layout.runnerSeedDir, "run.sh");
		if (!fs.existsSync(seededMarker) || !fs.existsSync(runSh)) {
			return false;
		}
		fs.mkdirSync(targetRunner, { recursive: true, mode: 0o777 });
		// Hardlink-clone when on the same filesystem so concurrent runs don't duplicate 708 MiB.
		try {
			execFileSync("cp", ["-al", `${layout.runnerSeedDir}/.`, targetRunner], { stdio: ["pipe", "pipe", "pipe"] });
			return true;
		} catch {
			fs.rmSync(targetRunner, { recursive: true, force: true });
			fs.mkdirSync(targetRunner, { recursive: true, mode: 0o777 });
			execFileSync("cp", ["-a", "--reflink=auto", `${layout.runnerSeedDir}/.`, targetRunner], { stdio: ["pipe", "pipe", "pipe"] });
			return true;
		}
	} finally {
		release();
	}
}

function publishRunnerSeedFromRun(layout, runDir) {
	const sourceRunner = path.join(runDir, "runner");
	if (!fs.existsSync(path.join(sourceRunner, ".seeded")) || !fs.existsSync(path.join(sourceRunner, "run.sh"))) {
		return;
	}
	const release = acquireLockDir(layout.runnerLockDir);
	try {
		if (fs.existsSync(path.join(layout.runnerSeedDir, ".seeded")) && fs.existsSync(path.join(layout.runnerSeedDir, "run.sh"))) {
			return;
		}
		const staging = `${layout.runnerSeedDir}.staging-${process.pid}`;
		fs.rmSync(staging, { recursive: true, force: true });
		fs.mkdirSync(staging, { recursive: true, mode: 0o777 });
		execFileSync("cp", ["-a", `${sourceRunner}/.`, staging], { stdio: ["pipe", "pipe", "pipe"] });
		for (const ephemeral of [".runner", ".credentials", ".credentials_rsaparams"]) {
			fs.rmSync(path.join(staging, ephemeral), { force: true });
		}
		fs.rmSync(layout.runnerSeedDir, { recursive: true, force: true });
		fs.renameSync(staging, layout.runnerSeedDir);
	} catch {
		// Best-effort seed publication; next run can re-seed if needed.
	} finally {
		release();
	}
}

export function ensureUidAlignedRunnerImage(repoRoot, options = {}) {
	const env = options.env ?? process.env;
	if (env.LOCAL_CI_RUNNER_IMAGE?.trim()) {
		return env.LOCAL_CI_RUNNER_IMAGE.trim();
	}
	if ((options.platform ?? process.platform) !== "linux") {
		return undefined;
	}
	const dockerfile = path.join(repoRoot, ".github", "local-ci", "Dockerfile");
	if (!fs.existsSync(dockerfile)) {
		return undefined;
	}
	const uid = typeof process.getuid === "function" ? process.getuid() : 1000;
	const gid = typeof process.getgid === "function" ? process.getgid() : 1000;
	const hash = crypto.createHash("sha256").update(fs.readFileSync(dockerfile)).digest("hex").slice(0, 12);
	const tag = `ao-local-ci-runner:${hash}-u${uid}-g${gid}`;
	const runDocker =
		options.runDocker ??
		((args) => execFileSync("docker", args, { stdio: ["pipe", "pipe", "pipe"] }));
	try {
		runDocker(["image", "inspect", tag]);
		return tag;
	} catch {
		// Image not built yet — build once with host UID/GID.
	}
	try {
		runDocker([
			"build",
			"-t",
			tag,
			"--build-arg",
			`HOST_UID=${uid}`,
			"--build-arg",
			`HOST_GID=${gid}`,
			"-f",
			dockerfile,
			path.dirname(dockerfile),
		]);
		return tag;
	} catch {
		// Fall back to run-local-ci's default discovery if Docker build fails or Docker is down.
		return undefined;
	}
}

function buildRunId(now = new Date()) {
	const ts = now.toISOString().replace(/[:.]/g, "-");
	const rand = crypto.randomBytes(3).toString("hex");
	return `run-${ts}-${process.pid}-${rand}`;
}

export async function runLocalCi(args, options = {}) {
	const env = { ...(options.env ?? process.env) };
	const repoRoot = options.repoRoot ?? resolveRepoRoot();
	const layout = options.layout ?? resolveLocalCiLayout({ ...options, env });

	// Pre-run orphan recovery before allocating new run workspace.
	const preGc = collectLocalCiRuns({ ...options, env, layout, dryRun: false });
	if (preGc.removed > 0) {
		console.error(`[local-ci] Recovered ${preGc.removed} orphaned run workspace(s), reclaimed ${preGc.reclaimedBytes} bytes.`);
	}

	fs.mkdirSync(layout.runsRoot, { recursive: true, mode: 0o700 });
	fs.mkdirSync(layout.sharedCacheDir, { recursive: true, mode: 0o777 });
	fs.mkdirSync(layout.stateDir, { recursive: true, mode: 0o700 });
	fs.mkdirSync(layout.logDir, { recursive: true, mode: 0o700 });

	const runId = buildRunId();
	const runDir = path.join(layout.runsRoot, runId);
	fs.mkdirSync(runDir, { recursive: true, mode: 0o700 });
	fs.symlinkSync(layout.sharedCacheDir, path.join(runDir, "cache"));
	prepareRunnerSeedInRun(layout, runDir);

	const procInfo = readProcessStartTimeTicks(process.pid, options);
	const manifestPath = path.join(runDir, RUN_MANIFEST_NAME);
	const manifest = {
		version: RUN_MANIFEST_VERSION,
		runId,
		pid: process.pid,
		pidStartTimeTicks: procInfo.startTimeTicks ?? null,
		sessionId: env.AO_SESSION_ID || null,
		repoRoot,
		dockerLabel: `ao.local_ci_run=${runId}`,
		createdAt: new Date().toISOString(),
		exitedAt: null,
		status: "running",
		exitCode: null,
		diagnosticsRetained: false,
		cleanupError: null,
	};
	writeJsonAtomic(manifestPath, manifest);

	const runnerImage = ensureUidAlignedRunnerImage(repoRoot, { ...options, env });
	const childEnv = {
		...env,
		LOCAL_CI_WORKING_DIR: runDir,
		LOCAL_CI_STATE_DIR: layout.stateDir,
		LOCAL_CI_LOG_DIR: layout.logDir,
		LOCAL_CI_LOG_RETAIN_DAYS: String(resolvePositiveInt(env.LOCAL_CI_LOG_RETAIN_DAYS, DEFAULT_LOG_RETAIN_DAYS)),
		LOCAL_CI_LOG_RETAIN_RUNS: String(resolvePositiveInt(env.LOCAL_CI_LOG_RETAIN_RUNS, DEFAULT_LOG_RETAIN_RUNS)),
		...(runnerImage ? { LOCAL_CI_RUNNER_IMAGE: runnerImage } : {}),
	};

	const spawnChild =
		options.spawnChild ??
		((cmd, cmdArgs, spawnOpts) => spawn(cmd, cmdArgs, spawnOpts));
	const bin = env.AO_LOCAL_CI_BIN?.trim() || "npx";
	const binArgs = env.AO_LOCAL_CI_BIN?.trim() ? args : ["--yes", "@redwoodjs/agent-ci", ...args];

	let exitCode = 1;
	let signalReceived = null;
	let child;

	const finalizeWorkspace = (statusLabel, code) => {
		publishRunnerSeedFromRun(layout, runDir);
		manifest.exitedAt = new Date().toISOString();
		manifest.status = statusLabel;
		manifest.exitCode = code;
		manifest.diagnosticsRetained = true;
		writeJsonAtomic(manifestPath, manifest);
		const diagSummary = retainRunDiagnostics(runDir, path.join(layout.retainedDiagnosticsDir, runId), options);

		const containers = inspectRunContainers(manifest, options).allContainers ?? [];
		removeDeadRunContainers(containers, options);

		try {
			const bytes = measureTreeBytes(runDir);
			removeDisposableTree(layout.runsRoot, runDir, options);
			console.error(
				`[local-ci] Reclaimed workspace ${runId} (${bytes} bytes; retained ${diagSummary.retainedFiles} diagnostic file(s)).`,
			);
		} catch (err) {
			manifest.cleanupError = err.message;
			try {
				writeJsonAtomic(manifestPath, manifest);
			} catch {
				// Best-effort.
			}
			console.error(`[local-ci] Warning: failed to clean workspace ${runDir}: ${err.message}`);
		}
	};

	try {
		exitCode = await new Promise((resolve) => {
			child = spawnChild(bin, binArgs, {
				cwd: repoRoot,
				env: childEnv,
				stdio: "inherit",
			});
			if (Number.isInteger(child?.pid) && child.pid > 0) {
				manifest.childPid = child.pid;
				manifest.childPidStartTimeTicks = readProcessStartTimeTicks(child.pid, options).startTimeTicks ?? null;
				try {
					writeJsonAtomic(manifestPath, manifest);
				} catch {
					// Best-effort child PID persistence.
				}
			}

			const makeForwarder = (sigName) => () => {
				signalReceived = sigName;
				try {
					child?.kill(sigName);
				} catch {
					// Child may already be exiting.
				}
			};
			const onSigInt = makeForwarder("SIGINT");
			const onSigTerm = makeForwarder("SIGTERM");
			const onSigHup = makeForwarder("SIGHUP");
			const removeSignalHandlers = () => {
				process.removeListener("SIGINT", onSigInt);
				process.removeListener("SIGTERM", onSigTerm);
				process.removeListener("SIGHUP", onSigHup);
			};
			process.on("SIGINT", onSigInt);
			process.on("SIGTERM", onSigTerm);
			process.on("SIGHUP", onSigHup);

			child.on("error", (err) => {
				console.error(`[local-ci] Failed to launch ${bin}: ${err.message}`);
				removeSignalHandlers();
				resolve(1);
			});
			child.on("exit", (code, sig) => {
				removeSignalHandlers();
				if (sig) {
					signalReceived = signalReceived || sig;
					resolve(128 + (os.constants.signals[sig] ?? 15));
				} else {
					resolve(code ?? 1);
				}
			});
		});
	} finally {
		const finalStatus = signalReceived ? "cancelled" : exitCode === 0 ? "passed" : "failed";
		finalizeWorkspace(finalStatus, exitCode);
		pruneSharedCaches({ ...options, env, layout, dryRun: false });
	}

	return exitCode;
}

function parseGcArgs(args) {
	const parsed = { dryRun: false, json: false, includeCaches: false, limit: DEFAULT_RUN_GC_LIMIT };
	for (let i = 0; i < args.length; i++) {
		const arg = args[i];
		if (arg === "--dry-run") {
			parsed.dryRun = true;
		} else if (arg === "--json") {
			parsed.json = true;
		} else if (arg === "--include-caches") {
			parsed.includeCaches = true;
		} else if (arg === "--limit" && args[i + 1]) {
			parsed.limit = resolvePositiveInt(args[++i], DEFAULT_RUN_GC_LIMIT);
		} else if (arg.startsWith("--limit=")) {
			parsed.limit = resolvePositiveInt(arg.slice("--limit=".length), DEFAULT_RUN_GC_LIMIT);
		}
	}
	return parsed;
}

function printUsage() {
	console.log(`Usage: npm run local-ci -- <command> [options]

Commands:
  run [args...]            Run @redwoodjs/agent-ci with isolated workspaces, UID-matched runner, and immediate cleanup
  gc [--dry-run] [--json] [--include-caches] [--limit N]
                           Inspect or reclaim orphaned Local CI run workspaces (and optional shared caches)
  status [--json]          Read-only dry-run inventory of Local CI runs and shared caches
`);
}

export async function main(argv = process.argv.slice(2)) {
	const cmd = argv[0];
	if (!cmd || cmd === "--help" || cmd === "-h") {
		printUsage();
		return 0;
	}
	if (cmd === "run") {
		return runLocalCi(argv);
	}
	if (cmd === "gc" || cmd === "status") {
		const opts = parseGcArgs(argv.slice(1));
		if (cmd === "status") {
			opts.dryRun = true;
			opts.includeCaches = true;
		}
		const layout = resolveLocalCiLayout();
		const runsReport = collectLocalCiRuns({ layout, dryRun: opts.dryRun, limit: opts.limit });
		const cacheReport = opts.includeCaches ? pruneSharedCaches({ layout, dryRun: opts.dryRun }) : null;
		if (opts.json) {
			console.log(JSON.stringify({ runs: runsReport, caches: cacheReport }, null, 2));
		} else {
			console.log(`Local CI runs root: ${runsReport.root} (dryRun=${runsReport.dryRun})`);
			console.log(`  scanned=${runsReport.scanned} eligible=${runsReport.eligible} removed=${runsReport.removed} reclaimableBytes=${runsReport.reclaimableBytes} reclaimedBytes=${runsReport.reclaimedBytes}`);
			for (const entry of runsReport.entries) {
				console.log(`  - [${entry.action}] ${entry.runId || entry.path} (${entry.bytes} bytes): ${entry.reason}${entry.error ? ` — ${entry.error}` : ""}`);
			}
			if (cacheReport) {
				console.log(`Local CI shared cache root: ${cacheReport.cacheRoot} (before=${cacheReport.totalCacheBytesBefore} bytes, goBuildCacheSeparate=true)`);
				if (cacheReport.skipped) {
					console.log(`  cache prune skipped: ${cacheReport.skipReason}`);
				} else {
					console.log(`  reclaimableBytes=${cacheReport.reclaimableBytes} reclaimedBytes=${cacheReport.reclaimedBytes}`);
				}
			}
		}
		return runsReport.entries.some((e) => e.action === "failed") ? 1 : 0;
	}
	// Pass through other subcommands (e.g. retry, abort, clean) with matching layout env.
	return runLocalCi(argv);
}

if (import.meta.url === pathToFileURL(process.argv[1]).href) {
	main()
		.then((code) => process.exit(code))
		.catch((err) => {
			console.error(`[local-ci] Fatal error: ${err?.message ?? String(err)}`);
			process.exit(1);
		});
}
