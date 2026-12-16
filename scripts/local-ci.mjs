#!/usr/bin/env node
import { execFileSync, spawn } from "node:child_process";
import crypto from "node:crypto";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

export const RUN_MANIFEST_NAME = ".ao-local-ci-run.json";
export const RUN_MANIFEST_VERSION = 1;
export const RUNNER_SEED_MANIFEST_NAME = ".ao-runner-seed.json";
export const RUNNER_SEED_MANIFEST_VERSION = 1;
export const LEASE_VERSION = 1;
export const DEFAULT_RUN_GC_LIMIT = 64;
export const MAX_RUN_GC_LIMIT = 256;
export const DEFAULT_RETAINED_DIAG_CAP_BYTES = 32 * 1024 * 1024;
export const DEFAULT_RETAINED_FILE_CAP_BYTES = 4 * 1024 * 1024;
export const DEFAULT_CACHE_RETAIN_SNAPSHOTS = 3;
export const DEFAULT_CACHE_RETAIN_DAYS = 14;
export const DEFAULT_CACHE_MAX_BYTES = 8 * 1024 * 1024 * 1024;
export const DEFAULT_LOG_RETAIN_DAYS = 7;
export const DEFAULT_LOG_RETAIN_RUNS = 20;
const ORPHAN_LOCK_EMPTY_GRACE_MS = 5_000;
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
 * - shared reusable caches, active run leases, and runner seed (`cacheRoot`)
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
	const aoDataRoot = aoDataDir ? path.resolve(aoDataDir) : path.join(homedir, ".ao");

	const defaultBase = explicitRoot
		? path.resolve(explicitRoot)
		: path.join(aoDataRoot, "local-ci");

	const runsRoot = env.AO_LOCAL_CI_RUNS_DIR?.trim()
		? path.resolve(env.AO_LOCAL_CI_RUNS_DIR.trim())
		: path.join(defaultBase, "runs");

	const cacheRoot = env.AO_LOCAL_CI_CACHE_DIR?.trim()
		? path.resolve(env.AO_LOCAL_CI_CACHE_DIR.trim())
		: path.join(defaultBase, "cache-root");

	const stateDir = env.LOCAL_CI_STATE_DIR?.trim()
		? path.resolve(env.LOCAL_CI_STATE_DIR.trim())
		: path.join(defaultBase, "state");

	const logDir = env.LOCAL_CI_LOG_DIR?.trim()
		? path.resolve(env.LOCAL_CI_LOG_DIR.trim())
		: path.join(stateDir, "logs");

	return {
		runsRoot,
		cacheRoot,
		sharedCacheDir: path.join(cacheRoot, "cache"),
		leasesDir: path.join(cacheRoot, "leases"),
		cacheLockDir: path.join(cacheRoot, ".cache-gc.lock"),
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

function unescapeMountInfoPath(raw) {
	return raw.replace(/\\([0-7]{3})/g, (_, oct) => String.fromCharCode(Number.parseInt(oct, 8)));
}

/**
 * Read active mount points from `/proc/self/mountinfo` on Linux.
 * Fails closed (throws) if mountinfo cannot be read on Linux so same-device
 * bind mounts can never pass undetected.
 */
export function readMountPoints(options = {}) {
	if (options.readMountPoints) {
		return options.readMountPoints();
	}
	const platform = options.platform ?? process.platform;
	if (platform !== "linux") {
		return [];
	}
	const mountInfoPath = options.mountInfoPath ?? "/proc/self/mountinfo";
	const raw = fs.readFileSync(mountInfoPath, "utf8");
	const points = [];
	for (const line of raw.split("\n")) {
		if (!line.trim()) {
			continue;
		}
		const fields = line.split(" ");
		if (fields.length < 5) {
			continue;
		}
		points.push(path.resolve(unescapeMountInfoPath(fields[4])));
	}
	return points;
}

export function checkNoMountBoundaryInside(targetReal, mountPoints) {
	for (const mp of mountPoints) {
		if (mp === targetReal || mp.startsWith(targetReal + path.sep)) {
			throw new Error(`refusing to delete across mount boundary at ${mp}`);
		}
	}
}

/**
 * Verify targetDir is a real directory strictly contained inside rootDir,
 * has no symlink components at rootDir or targetDir, and stays on the same
 * filesystem device.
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
 * Full pre-deletion containment check:
 * 1. Verifies rootDir and targetDir are real non-symlink directories on the same dev.
 * 2. Verifies no mount point (including same-device bind mounts) exists at or inside targetReal.
 * 3. Walks the entire subtree with lstat/readdir without following symlinks, refusing
 *    inaccessible (EACCES/EPERM) directories or cross-mount entries rather than
 *    elevating deletion authority over uninspected subtrees.
 */
export function verifyTreeContainment(rootDir, targetDir, options = {}) {
	const { rootReal, targetReal, rootStat, targetStat } = assertContainedRealDir(rootDir, targetDir);
	const mountPoints = readMountPoints(options);
	checkNoMountBoundaryInside(targetReal, mountPoints);

	let totalBytes = 0;
	const stack = [targetReal];
	while (stack.length > 0) {
		const current = stack.pop();
		const entries = fs.readdirSync(current, { withFileTypes: true });
		for (const entry of entries) {
			const full = path.join(current, entry.name);
			const st = fs.lstatSync(full);
			if (st.dev !== rootStat.dev) {
				throw new Error(`entry crosses mount boundary: ${full}`);
			}
			if (st.isSymbolicLink()) {
				totalBytes += st.size;
				continue;
			}
			if (st.isDirectory()) {
				checkNoMountBoundaryInside(full, mountPoints);
				stack.push(full);
			} else {
				totalBytes += st.size;
			}
		}
	}

	return {
		rootReal,
		targetReal,
		dev: targetStat.dev,
		ino: targetStat.ino,
		totalBytes,
	};
}

/**
 * Walk a directory tree without following symlinks, failing closed on mount
 * crossings or unreadable subdirectories.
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
	const rootReal = fs.realpathSync(rootDir);
	const mountPoints = readMountPoints(options);
	checkNoMountBoundaryInside(rootReal, mountPoints);

	let total = 0;
	const stack = [rootReal];
	while (stack.length > 0) {
		const current = stack.pop();
		const entries = fs.readdirSync(current, { withFileTypes: true });
		for (const entry of entries) {
			const full = path.join(current, entry.name);
			const st = fs.lstatSync(full);
			if (st.dev !== rootDev) {
				throw new Error(`entry crosses mount boundary: ${full}`);
			}
			if (st.isSymbolicLink()) {
				total += st.size;
				continue;
			}
			if (st.isDirectory()) {
				checkNoMountBoundaryInside(full, mountPoints);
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
	const tmp = `${filePath}.${process.pid}.${Date.now()}.${crypto.randomBytes(2).toString("hex")}.tmp`;
	fs.writeFileSync(tmp, JSON.stringify(payload, null, 2) + "\n", { mode });
	fs.renameSync(tmp, filePath);
}

export function readPidNamespace(options = {}) {
	if (options.readPidNamespace) {
		return options.readPidNamespace();
	}
	const platform = options.platform ?? process.platform;
	if (platform !== "linux") {
		return "non-linux";
	}
	const procRoot = options.procRoot ?? "/proc";
	try {
		return fs.readlinkSync(path.join(procRoot, "self", "ns", "pid"));
	} catch {
		return null;
	}
}

export function parseProcStatFields(raw) {
	const closeParen = raw.lastIndexOf(")");
	if (closeParen === -1) {
		return null;
	}
	// Fields after ") " start at field 3 (state); ppid is field 4 (idx 1), pgid is field 5 (idx 2), starttime is field 22 (idx 19).
	const fields = raw.slice(closeParen + 2).trim().split(/\s+/);
	const ppid = Number.parseInt(fields[1], 10);
	const pgid = Number.parseInt(fields[2], 10);
	const startTimeTicks = fields[19];
	if (!startTimeTicks || !/^\d+$/.test(startTimeTicks)) {
		return null;
	}
	return {
		state: fields[0] || "",
		ppid: Number.isFinite(ppid) ? ppid : null,
		pgid: Number.isFinite(pgid) ? pgid : null,
		startTimeTicks,
	};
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
		const parsed = parseProcStatFields(raw);
		if (!parsed) {
			return { status: "unknown", reason: "malformed /proc stat entry" };
		}
		return { status: "alive", pgid: parsed.pgid, startTimeTicks: parsed.startTimeTicks };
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

function verifyPidNamespaceMatches(ownerRecord, options = {}) {
	const platform = options.platform ?? process.platform;
	if (platform !== "linux") {
		return { ok: true };
	}
	const currentNs = readPidNamespace(options);
	if (!ownerRecord?.pidNamespace || !currentNs) {
		return { ok: false, reason: "pid namespace evidence is missing or unavailable" };
	}
	if (ownerRecord.pidNamespace !== currentNs) {
		return { ok: false, reason: `pid namespace mismatch (${ownerRecord.pidNamespace} != ${currentNs})` };
	}
	return { ok: true };
}

export function isLauncherProcessActive(manifest, options = {}) {
	const nsCheck = verifyPidNamespaceMatches(manifest, options);
	if (!nsCheck.ok) {
		return { state: "unknown", reason: nsCheck.reason };
	}
	const pid = manifest?.pid;
	if (!Number.isInteger(pid) || pid <= 0) {
		return { state: "unknown", reason: "manifest missing valid launcher pid" };
	}
	if (options.ignorePid !== pid) {
		const launcherCheck = checkSinglePidActive(pid, manifest.pidStartTimeTicks, "launcher", options);
		if (launcherCheck.state !== "exited") {
			return launcherCheck;
		}
	}
	if (Number.isInteger(manifest?.childPid) && manifest.childPid > 0) {
		const childCheck = checkSinglePidActive(manifest.childPid, manifest.childPidStartTimeTicks, "runner child", options);
		if (childCheck.state !== "exited") {
			return childCheck;
		}
	}
	return { state: "exited", reason: "tracked launcher and child pids are absent" };
}

function collectDetachedWorkerPids(runDir) {
	const pids = [];
	const runsSub = path.join(runDir, "runs");
	if (!fs.existsSync(runsSub)) {
		return pids;
	}
	let entries;
	try {
		entries = fs.readdirSync(runsSub, { withFileTypes: true });
	} catch {
		return pids;
	}
	for (const entry of entries) {
		if (!entry.isDirectory()) {
			continue;
		}
		const markerPath = path.join(runsSub, entry.name, "detached.json");
		try {
			const st = fs.lstatSync(markerPath);
			if (!st.isFile() || st.isSymbolicLink()) {
				continue;
			}
			const parsed = JSON.parse(fs.readFileSync(markerPath, "utf8"));
			if (Number.isInteger(parsed?.workerPid) && parsed.workerPid > 0) {
				pids.push(parsed.workerPid);
			}
		} catch {
			// Ignore missing/malformed detached markers.
		}
	}
	return pids;
}

function hasMatchingPgidOrDescendant(records, targetPgid, rootPids) {
	if (targetPgid) {
		for (const rec of records) {
			if (rec.pgid === targetPgid) {
				return {
					state: "active",
					reason: `descendant process ${rec.pid} still running in pgid ${targetPgid}`,
				};
			}
		}
	}
	if (rootPids.size > 0) {
		const childrenByParent = new Map();
		for (const rec of records) {
			if (rec.ppid && rec.ppid > 0) {
				let list = childrenByParent.get(rec.ppid);
				if (!list) {
					list = [];
					childrenByParent.set(rec.ppid, list);
				}
				list.push(rec.pid);
			}
		}
		const queue = [...rootPids];
		const visited = new Set(rootPids);
		while (queue.length > 0) {
			const parentPid = queue.shift();
			for (const childPid of childrenByParent.get(parentPid) ?? []) {
				if (!visited.has(childPid)) {
					return {
						state: "active",
						reason: `descendant process ${childPid} still running under ${parentPid}`,
					};
				}
			}
		}
	}
	return null;
}

function defaultListDarwinProcesses() {
	const tableRaw = execFileSync("ps", ["-axo", "pid=,ppid=,pgid="], {
		encoding: "utf8",
		stdio: ["pipe", "pipe", "pipe"],
	});
	const envRaw = execFileSync("ps", ["-xeww", "-o", "pid=,command="], {
		encoding: "utf8",
		stdio: ["pipe", "pipe", "pipe"],
	});
	return { tableRaw, envRaw };
}

function inspectDarwinProcessTree(manifest, rootPids, options = {}) {
	let snapshot;
	try {
		snapshot = (options.listDarwinProcesses ?? defaultListDarwinProcesses)();
	} catch (err) {
		return { state: "unknown", reason: `cannot inspect darwin process tree: ${err.message}` };
	}
	const records = [];
	for (const line of String(snapshot?.tableRaw ?? "").split("\n")) {
		const trimmed = line.trim();
		if (!trimmed) {
			continue;
		}
		const match = trimmed.match(/^(\d+)\s+(\d+)\s+(\d+)$/);
		if (!match) {
			continue;
		}
		const pid = Number.parseInt(match[1], 10);
		if (options.ignorePid && pid === options.ignorePid) {
			continue;
		}
		records.push({
			pid,
			ppid: Number.parseInt(match[2], 10),
			pgid: Number.parseInt(match[3], 10),
		});
	}
	if (records.length === 0) {
		return { state: "unknown", reason: "darwin process table inspection returned no entries" };
	}

	const targetPgid = Number.isInteger(manifest.pgid) && manifest.pgid > 0 ? manifest.pgid : null;
	const activeTree = hasMatchingPgidOrDescendant(records, targetPgid, rootPids);
	if (activeTree) {
		return activeTree;
	}

	const envNeedle = manifest.runId ? `AO_LOCAL_CI_RUN_ID=${manifest.runId}` : null;
	if (envNeedle) {
		for (const line of String(snapshot?.envRaw ?? "").split("\n")) {
			const match = line.match(/^\s*(\d+)\s+(.*)$/);
			if (!match) {
				continue;
			}
			const pid = Number.parseInt(match[1], 10);
			if (options.ignorePid && pid === options.ignorePid) {
				continue;
			}
			if (match[2].split(/\s+/).includes(envNeedle)) {
				return { state: "active", reason: `descendant process ${pid} still running for ${manifest.runId}` };
			}
		}
	}

	return { state: "exited", reason: "all tracked processes and run descendants have exited" };
}

/**
 * Verify no descendant or detached worker belonging to this run is alive.
 * Checks namespace match, tracked PIDs/PGID, detached.json markers, and
 * full OS descendant trees (Linux `/proc`, macOS `ps`), failing closed when unsupported.
 */
export function inspectOwnedProcesses(manifest, runDir, options = {}) {
	if (options.inspectOwnedProcesses) {
		return options.inspectOwnedProcesses(manifest, runDir, options);
	}
	const baseCheck = isLauncherProcessActive(manifest, options);
	if (baseCheck.state !== "exited") {
		return baseCheck;
	}

	if (runDir) {
		for (const workerPid of collectDetachedWorkerPids(runDir)) {
			const workerCheck = checkSinglePidActive(workerPid, null, `detached worker ${workerPid}`, options);
			if (workerCheck.state !== "exited") {
				return workerCheck;
			}
		}
	}

	if (options.skipProcScan) {
		return { state: "unknown", reason: "full descendant process-tree scan was skipped" };
	}

	const rootPids = new Set(
		[manifest.pid, manifest.childPid].filter((p) => Number.isInteger(p) && p > 0 && p !== options.ignorePid),
	);
	const platform = options.platform ?? process.platform;
	if (platform === "darwin") {
		return inspectDarwinProcessTree(manifest, rootPids, options);
	}
	if (platform !== "linux") {
		return {
			state: "unknown",
			reason: `cannot confirm full descendant process tree on unsupported platform ${platform}`,
		};
	}

	const procRoot = options.procRoot ?? "/proc";
	let procEntries;
	try {
		procEntries = fs.readdirSync(procRoot, { withFileTypes: true });
	} catch (err) {
		return { state: "unknown", reason: `cannot inspect ${procRoot}: ${err.message}` };
	}

	const selfUid = typeof process.getuid === "function" ? process.getuid() : null;
	const targetPgid = Number.isInteger(manifest.pgid) && manifest.pgid > 0 ? manifest.pgid : null;
	const envNeedle = manifest.runId ? `AO_LOCAL_CI_RUN_ID=${manifest.runId}` : null;
	const minStartTicks =
		manifest.pidStartTimeTicks && /^\d+$/.test(manifest.pidStartTimeTicks)
			? BigInt(manifest.pidStartTimeTicks)
			: null;

	const statRecords = [];
	for (const entry of procEntries) {
		if (!/^\d+$/.test(entry.name)) {
			continue;
		}
		const pid = Number.parseInt(entry.name, 10);
		if (options.ignorePid && pid === options.ignorePid) {
			continue;
		}
		const pDir = path.join(procRoot, entry.name);
		let rawStat;
		try {
			rawStat = fs.readFileSync(path.join(pDir, "stat"), "utf8");
		} catch (err) {
			if (err && (err.code === "ENOENT" || err.code === "ESRCH")) {
				continue;
			}
			return { state: "unknown", reason: `cannot read /proc/${entry.name}/stat: ${err.message}` };
		}
		const parsed = parseProcStatFields(rawStat);
		if (parsed && targetPgid && parsed.pgid === targetPgid) {
			return { state: "active", reason: `descendant process ${entry.name} still running in pgid ${targetPgid}` };
		}
		statRecords.push({
			pid,
			name: entry.name,
			pDir,
			parsed,
			ppid: parsed?.ppid ?? null,
			pgid: parsed?.pgid ?? null,
		});
	}

	const activeTree = hasMatchingPgidOrDescendant(statRecords, targetPgid, rootPids);
	if (activeTree) {
		return activeTree;
	}

	// Check /proc/<pid>/environ for reparented/setsid descendants started at or after launcher.
	if (envNeedle) {
		for (const rec of statRecords) {
			if (minStartTicks !== null && rec.parsed?.startTimeTicks && BigInt(rec.parsed.startTimeTicks) < minStartTicks) {
				continue;
			}
			const envPath = path.join(rec.pDir, "environ");
			try {
				const envStat = fs.lstatSync(envPath);
				if (selfUid !== null && envStat.uid !== selfUid) {
					continue;
				}
				const rawEnv = fs.readFileSync(envPath, "utf8");
				if (rawEnv.split("\0").includes(envNeedle)) {
					return { state: "active", reason: `descendant process ${rec.name} still running for ${manifest.runId}` };
				}
			} catch (err) {
				if (err && (err.code === "ENOENT" || err.code === "ESRCH")) {
					continue;
				}
				// Unrelated non-dumpable host processes (e.g. systemd --user) return EACCES on
				// environ even when same-UID; only fail closed if cmdline implicates local-ci.
				if (err && err.code === "EACCES") {
					try {
						const cmdline = fs.readFileSync(path.join(rec.pDir, "cmdline"), "utf8");
						if (cmdline.includes("local-ci") || cmdline.includes("agent-ci")) {
							return { state: "unknown", reason: `cannot inspect /proc/${rec.name}/environ: ${err.message}` };
						}
					} catch {
						// Ignore exited process.
					}
					continue;
				}
				return { state: "unknown", reason: `cannot read /proc/${rec.name}/environ: ${err.message}` };
			}
		}
	}

	return { state: "exited", reason: "all tracked processes and run descendants have exited" };
}

export function defaultListDockerContainerDetails() {
	const idsRaw = execFileSync("docker", ["ps", "-aq"], { encoding: "utf8", stdio: ["pipe", "pipe", "pipe"] }).trim();
	if (!idsRaw) {
		return [];
	}
	const ids = idsRaw.split("\n").map((s) => s.trim()).filter(Boolean);
	if (ids.length === 0) {
		return [];
	}
	const inspectRaw = execFileSync("docker", ["inspect", ...ids], { encoding: "utf8", stdio: ["pipe", "pipe", "pipe"] });
	const inspected = JSON.parse(inspectRaw);
	return inspected.map((item) => ({
		id: item.Id || "",
		name: (item.Name || "").replace(/^\//, ""),
		state: (item.State?.Status || (item.State?.Running ? "running" : "exited")).toLowerCase(),
		labels: item.Config?.Labels || {},
		mounts: (item.Mounts || []).map((m) => m.Source).filter(Boolean),
		networks: Object.keys(item.NetworkSettings?.Networks || {}),
	}));
}

function collectRunRunnerNames(runDir) {
	const names = new Set();
	if (!runDir) {
		return names;
	}
	const runsSub = path.join(runDir, "runs");
	if (!fs.existsSync(runsSub)) {
		return names;
	}
	try {
		for (const entry of fs.readdirSync(runsSub, { withFileTypes: true })) {
			if (!entry.isDirectory()) {
				continue;
			}
			if (entry.name.startsWith("local-ci-") || entry.name.startsWith("agent-ci-")) {
				names.add(entry.name);
			}
		}
	} catch {
		// Ignore unreadable runs subdir here; containment checks catch it elsewhere.
	}
	return names;
}

function isMountUnderRunDir(mountSource, runDirReal) {
	const resolved = path.resolve(mountSource);
	return resolved === runDirReal || isSubPath(runDirReal, resolved);
}

/**
 * Inspect Docker containers positively owned by this run via:
 * - explicit `ao.local_ci_run=<runId>` label, OR
 * - bind mount Source inside `runDir`, OR
 * - runner/service container name or network matching an allocated runner dir in `runDir/runs/`.
 * Never matches solely on reusable `local-ci.pid`.
 */
export function inspectRunContainers(manifest, runDir, options = {}) {
	const listDetails = options.listDockerContainers ?? defaultListDockerContainerDetails;
	let containers;
	try {
		containers = listDetails();
	} catch (err) {
		return {
			state: "unknown",
			activeContainers: [],
			allContainers: [],
			reason: `docker probe failed: ${err?.message ?? String(err)}`,
		};
	}

	let runDirReal = null;
	if (runDir && fs.existsSync(runDir)) {
		try {
			runDirReal = fs.realpathSync(runDir);
		} catch {
			runDirReal = path.resolve(runDir);
		}
	}
	const runnerNames = collectRunRunnerNames(runDir);
	const runId = String(manifest.runId ?? "");

	const matching = containers.filter((c) => {
		const labels = c.labels || {};
		if (runId && (labels["ao.local_ci_run"] === runId || c.runLabel === runId)) {
			return true;
		}
		if (runDirReal && Array.isArray(c.mounts) && c.mounts.some((src) => isMountUnderRunDir(src, runDirReal))) {
			return true;
		}
		for (const rn of runnerNames) {
			if (c.name === rn || c.name.startsWith(`${rn}-svc-`)) {
				return true;
			}
			if (Array.isArray(c.networks) && (c.networks.includes(`local-ci-net-${rn}`) || c.networks.includes(`agent-ci-net-${rn}`))) {
				return true;
			}
		}
		return false;
	});

	const active = matching.filter(
		(c) => c.state === "running" || c.state === "restarting" || c.state === "paused" || c.state === "created",
	);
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
		reason: "no active owned runner containers found",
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
 * Requires positive termination evidence of the full process tree and owned
 * Docker containers; fails closed on ambiguous namespace, active/unknown
 * descendants, or Docker probe failure.
 */
export function evaluateRunEligibility(runDir, manifest, options = {}) {
	const procCheck = inspectOwnedProcesses(manifest, runDir, options);
	if (procCheck.state !== "exited") {
		return { eligible: false, reason: procCheck.reason };
	}

	const containerCheck = inspectRunContainers(manifest, runDir, options);
	if (containerCheck.state !== "none") {
		return { eligible: false, reason: containerCheck.reason, containers: containerCheck.allContainers };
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
		reason: "confirmed dead runner process tree and no active owned containers",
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

function ensureContainedDirectory(rootDir, targetDir, options = {}) {
	const createDirs = options.createDirs !== false;
	const rootResolved = path.resolve(rootDir);
	const targetResolved = path.resolve(targetDir);
	const rootRel = path.relative(rootResolved, targetResolved);
	if (
		rootRel !== "" &&
		rootRel !== "." &&
		!isSubPath(rootResolved, targetResolved)
	) {
		throw new Error(`retention destination escapes configured root: ${targetDir}`);
	}

	// If rootResolved itself does not exist yet (e.g. cold GC before logs dir exists),
	// walk up to the nearest existing ancestor so every newly created segment is checked.
	let existingRoot = rootResolved;
	while (true) {
		try {
			fs.lstatSync(existingRoot);
			break;
		} catch (err) {
			if (!err || err.code !== "ENOENT") {
				throw err;
			}
			const parent = path.dirname(existingRoot);
			if (parent === existingRoot) {
				throw err;
			}
			existingRoot = parent;
		}
	}

	const startStat = fs.lstatSync(existingRoot);
	if (!startStat.isDirectory() || startStat.isSymbolicLink()) {
		throw new Error(`retention root is not a real directory: ${existingRoot}`);
	}
	const startReal = fs.realpathSync(existingRoot);
	const mountPoints = options.mountPoints ?? readMountPoints(options);
	checkNoMountBoundaryInside(startReal, mountPoints);

	const relFromStart = path.relative(existingRoot, targetResolved);
	if (relFromStart === "" || relFromStart === ".") {
		return { rootReal: startReal, targetReal: startReal, dev: startStat.dev };
	}
	if (relFromStart.startsWith(".." + path.sep) || relFromStart === ".." || path.isAbsolute(relFromStart)) {
		throw new Error(`retention destination escapes configured root: ${targetDir}`);
	}

	let current = startReal;
	let rootReal = existingRoot === rootResolved ? startReal : null;
	const rootSegCount = existingRoot === rootResolved
		? 0
		: path.relative(existingRoot, rootResolved).split(path.sep).filter(Boolean).length;
	const segments = relFromStart.split(path.sep).filter(Boolean);
	for (let i = 0; i < segments.length; i++) {
		const seg = segments[i];
		if (seg === "." || seg === "..") {
			throw new Error(`invalid path segment in retention destination: ${targetDir}`);
		}
		const next = path.join(current, seg);
		let st = null;
		try {
			st = fs.lstatSync(next);
		} catch (err) {
			if (!err || err.code !== "ENOENT") {
				throw err;
			}
		}
		if (st) {
			if (st.isSymbolicLink() || !st.isDirectory()) {
				throw new Error(`refusing symlink or non-directory in retention destination: ${next}`);
			}
			if (st.dev !== startStat.dev) {
				throw new Error(`retention destination crosses mount boundary: ${next}`);
			}
		} else {
			if (!createDirs) {
				return { rootReal, targetReal: null, dev: startStat.dev };
			}
			fs.mkdirSync(next, { mode: 0o700 });
			const created = fs.lstatSync(next);
			if (created.isSymbolicLink() || !created.isDirectory() || created.dev !== startStat.dev) {
				throw new Error(`retention destination failed post-mkdir identity check: ${next}`);
			}
		}
		const nextReal = fs.realpathSync(next);
		if (!isSubPath(current, nextReal) || !isSubPath(rootReal ?? startReal, nextReal)) {
			throw new Error(`retention destination escapes configured root: ${next}`);
		}
		checkNoMountBoundaryInside(nextReal, mountPoints);
		current = nextReal;
		if (!rootReal && i === rootSegCount - 1) {
			rootReal = nextReal;
		}
	}

	return { rootReal: rootReal ?? startReal, targetReal: current, dev: startStat.dev };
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
	const mountPoints = readMountPoints(options);
	const configuredRoot = options.retainedRoot ? path.resolve(options.retainedRoot) : path.dirname(path.resolve(retainedRunDir));
	if (!isSubPath(configuredRoot, path.resolve(retainedRunDir))) {
		throw new Error(`retention destination escapes configured root: ${retainedRunDir}`);
	}
	// Pre-validate any existing components of the destination (without creating empty directories yet)
	// so symlinked roots/ancestors fail closed even when a run has no retained candidates.
	ensureContainedDirectory(configuredRoot, retainedRunDir, { ...options, mountPoints, createDirs: false });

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
				const resolved = path.resolve(full);
				if (mountPoints.some((mp) => mp === resolved || mp.startsWith(resolved + path.sep))) {
					continue;
				}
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
	const { targetReal: retainedReal } = ensureContainedDirectory(configuredRoot, retainedRunDir, {
		...options,
		mountPoints,
		createDirs: true,
	});

	for (const item of candidates) {
		if (item.size > maxFileBytes || summary.retainedBytes + item.size > maxTotalBytes) {
			summary.truncated = true;
			continue;
		}
		const dest = path.join(retainedReal, item.rel);
		try {
			const destDir = path.dirname(dest);
			if (destDir !== retainedReal) {
				ensureContainedDirectory(retainedReal, destDir, { ...options, mountPoints, createDirs: true });
			}
			try {
				const destStat = fs.lstatSync(dest);
				if (destStat.isSymbolicLink()) {
					throw new Error(`refusing symlink diagnostic target: ${dest}`);
				}
			} catch (lstatErr) {
				if (!lstatErr || lstatErr.code !== "ENOENT") {
					throw lstatErr;
				}
			}
			fs.copyFileSync(item.full, dest);
			summary.retainedFiles++;
			summary.retainedBytes += item.size;
			summary.files.push(item.rel);
		} catch (err) {
			summary.errors.push(`copy ${item.rel}: ${err.message}`);
		}
	}

	writeJsonAtomic(path.join(retainedReal, "retention-manifest.json"), {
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

function retainRunDiagnosticsIfNeeded(manifestPath, manifest, runDir, retainedRunDir, options = {}) {
	if (manifest.diagnosticsRetained) {
		return { retainedFiles: 0, retainedBytes: 0, truncated: false, files: [], errors: [] };
	}
	const summary = retainRunDiagnostics(runDir, retainedRunDir, options);
	if (summary.errors.length > 0) {
		throw new Error(`diagnostics retention incomplete: ${summary.errors.join("; ")}`);
	}
	manifest.diagnosticsRetained = true;
	writeJsonAtomic(manifestPath, manifest);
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

export function buildScopedContainerCleanupScript(expectedRunId) {
	const manifestCheck = expectedRunId
		? `
mf="/cleanup-target/${RUN_MANIFEST_NAME}"
if [ ! -f "$mf" ] || [ -L "$mf" ]; then
  echo "missing or symlink run manifest inside cleanup mount" >&2
  exit 2
fi
if ! grep -Eq '"runId"[[:space:]]*:[[:space:]]*"${expectedRunId.replace(/[^A-Za-z0-9._-]/g, "")}"' "$mf"; then
  echo "manifest runId mismatch inside cleanup mount" >&2
  exit 2
fi`
		: "";
	return `set -eu
if awk '$5 ~ /^\\/cleanup-target\\// { exit 1 }' /proc/self/mountinfo; then
  :
else
  echo "nested mount detected inside container cleanup view" >&2
  exit 2
fi${manifestCheck}
find -P /cleanup-target -xdev -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +`;
}

export function defaultContainerTreeRemover(targetRealDir, options = {}) {
	const image = selectScopedCleanupImage(options);
	const env = options.env ?? process.env;
	const labelArgs = env.AO_SESSION_ID ? ["--label", `ao.session=${env.AO_SESSION_ID}`] : [];
	const script = buildScopedContainerCleanupScript(options.expectedRunId);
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
			script,
		],
		{ stdio: ["pipe", "pipe", "pipe"] },
	);
}

function isPermissionDeniedError(err) {
	return Boolean(err && (err.code === "EACCES" || err.code === "EPERM"));
}

/**
 * Path-contained, mount-verified, symlink-safe removal for disposable trees.
 * Fails closed on nested/bind mounts, symlinks, inaccessible subtrees, or
 * path replacement between inspection and deletion.
 */
export function removeDisposableTree(runsRoot, targetDir, options = {}) {
	const verified = verifyTreeContainment(runsRoot, targetDir, options);
	const { targetReal, dev, ino } = verified;
	const assertSameTarget = () => {
		const current = fs.lstatSync(targetReal);
		if (!current.isDirectory() || current.isSymbolicLink() || current.dev !== dev || current.ino !== ino) {
			throw new Error(`target directory identity changed before deletion: ${targetReal}`);
		}
	};

	const rmSync = options.rmSync ?? fs.rmSync;
	const removeHostChildren = () => {
		if (!options.expectedRunId) {
			rmSync(targetReal, { recursive: true, force: true });
			return;
		}
		// Keep .ao-local-ci-run.json until last so a mid-tree EACCES leaves the
		// manifest intact for container-side runId verification.
		const entries = fs.readdirSync(targetReal, { withFileTypes: true });
		for (const entry of entries) {
			if (entry.name === RUN_MANIFEST_NAME) {
				continue;
			}
			rmSync(path.join(targetReal, entry.name), { recursive: true, force: true });
		}
		rmSync(targetReal, { recursive: true, force: true });
	};

	try {
		assertSameTarget();
		removeHostChildren();
		return { removed: true, usedContainerHelper: false };
	} catch (err) {
		if (!isPermissionDeniedError(err)) {
			throw err;
		}
		// Unlink host-owned shared cache symlink first so container helper never sees it.
		const cacheLink = path.join(targetReal, "cache");
		try {
			if (fs.lstatSync(cacheLink).isSymbolicLink()) {
				fs.unlinkSync(cacheLink);
			}
		} catch {
			// Ignore if absent or unreadable; verifyTreeContainment will check below.
		}
		verifyTreeContainment(runsRoot, targetReal, options);
		assertSameTarget();
		const containerRemover = options.containerRemover ?? defaultContainerTreeRemover;
		containerRemover(targetReal, options);
		assertSameTarget();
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
		rmContainers(ids);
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
			bytes = measureTreeBytes(runDir, { ...options, rootDev: rootStat.dev });
		} catch (err) {
			result.entries.push({
				runId: mf.manifest.runId,
				path: runDir,
				category: "run-workspace",
				action: "skipped",
				reason: "containment verification failed",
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
			removeDeadRunContainers(eligibility.containers, options);
			if (!mf.manifest.exitedAt) {
				mf.manifest.exitedAt = new Date().toISOString();
				mf.manifest.status = mf.manifest.status === "running" ? "recovered" : mf.manifest.status;
				writeJsonAtomic(mf.manifestPath, mf.manifest);
			}
			retainRunDiagnosticsIfNeeded(
				mf.manifestPath,
				mf.manifest,
				runDir,
				path.join(layout.retainedDiagnosticsDir, mf.manifest.runId),
				{ ...options, retainedRoot: layout.logDir },
			);
			const removal = removeDisposableTree(layout.runsRoot, runDir, {
				...options,
				expectedRunId: mf.manifest.runId,
			});
			removeRunLeaseFile(layout, mf.manifest.runId);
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

/**
 * Acquire an exclusive directory lock with live-owner verification.
 * Never steals a lock solely based on age; only recovers a lock after
 * positively confirming the owning process is dead in the same PID namespace.
 */
export function acquireLockDir(lockDir, options = {}) {
	const timeoutMs = options.timeoutMs ?? 60_000;
	const waitMs = options.waitMs ?? 50;
	fs.mkdirSync(path.dirname(lockDir), { recursive: true, mode: 0o700 });
	const deadline = Date.now() + timeoutMs;
	const ownerFile = path.join(lockDir, "owner.json");
	const selfProc = readProcessStartTimeTicks(process.pid, options);
	const selfNs = readPidNamespace(options);

	while (true) {
		try {
			fs.mkdirSync(lockDir, { mode: 0o700 });
			writeJsonAtomic(ownerFile, {
				pid: process.pid,
				pidStartTimeTicks: selfProc.startTimeTicks ?? null,
				pidNamespace: selfNs,
				acquiredAt: new Date().toISOString(),
			});
			return () => {
				fs.rmSync(lockDir, { recursive: true, force: true });
			};
		} catch (err) {
			if (err.code !== "EEXIST") {
				throw err;
			}
			let owner = null;
			let ownerMissing = false;
			try {
				owner = JSON.parse(fs.readFileSync(ownerFile, "utf8"));
			} catch (readErr) {
				if (readErr && readErr.code === "ENOENT") {
					ownerMissing = true;
				}
			}

			if (ownerMissing) {
				let ageMs = 0;
				try {
					ageMs = Date.now() - fs.lstatSync(lockDir).mtimeMs;
				} catch {
					continue;
				}
				if (ageMs > ORPHAN_LOCK_EMPTY_GRACE_MS) {
					try {
						const entries = fs.readdirSync(lockDir);
						if (entries.length === 0) {
							fs.rmdirSync(lockDir);
							continue;
						}
					} catch {
						// Retry waiting.
					}
				}
			} else if (owner) {
				const nsCheck = verifyPidNamespaceMatches(owner, options);
				if (!nsCheck.ok) {
					throw new Error(`lock owner check failed closed (${nsCheck.reason}): ${lockDir}`);
				}
				const procCheck = checkSinglePidActive(owner.pid, owner.pidStartTimeTicks, "lock owner", options);
				if (procCheck.state === "exited") {
					fs.rmSync(lockDir, { recursive: true, force: true });
					continue;
				}
				if (procCheck.state === "unknown") {
					throw new Error(`lock owner liveness is unknown (${procCheck.reason}): ${lockDir}`);
				}
			}

			if (Date.now() >= deadline) {
				throw new Error(`Timed out waiting for lock held by active owner: ${lockDir}`);
			}
			Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, waitMs);
		}
	}
}

function registerRunLeaseFile(layout, manifest) {
	fs.mkdirSync(layout.leasesDir, { recursive: true, mode: 0o700 });
	writeJsonAtomic(path.join(layout.leasesDir, `${manifest.runId}.json`), {
		version: LEASE_VERSION,
		runId: manifest.runId,
		pid: manifest.pid,
		pidStartTimeTicks: manifest.pidStartTimeTicks ?? null,
		pidNamespace: manifest.pidNamespace ?? null,
		acquiredAt: new Date().toISOString(),
	});
}

function removeRunLeaseFile(layout, runId) {
	if (!runId) {
		return;
	}
	try {
		fs.rmSync(path.join(layout.leasesDir, `${runId}.json`), { force: true });
	} catch {
		// Best-effort lease removal.
	}
}

function checkActiveCacheLeases(layout, options = {}) {
	if (!fs.existsSync(layout.leasesDir)) {
		return { busy: false };
	}
	let entries;
	try {
		entries = fs.readdirSync(layout.leasesDir, { withFileTypes: true });
	} catch (err) {
		return { busy: true, reason: `cannot inspect active cache leases: ${err.message}` };
	}
	for (const entry of entries) {
		if (!entry.isFile() || !entry.name.endsWith(".json")) {
			continue;
		}
		const leasePath = path.join(layout.leasesDir, entry.name);
		let lease;
		try {
			lease = JSON.parse(fs.readFileSync(leasePath, "utf8"));
		} catch {
			return { busy: true, reason: `unreadable cache lease ${entry.name}` };
		}
		const runDir = lease?.runId ? path.join(layout.runsRoot, lease.runId) : null;
		const manifestPath = runDir ? path.join(runDir, RUN_MANIFEST_NAME) : null;
		let targetManifest = lease;
		if (manifestPath && fs.existsSync(manifestPath)) {
			try {
				targetManifest = JSON.parse(fs.readFileSync(manifestPath, "utf8"));
			} catch {
				return { busy: true, reason: `unreadable run manifest for lease ${lease.runId}` };
			}
		}
		const procCheck = inspectOwnedProcesses(targetManifest, runDir, options);
		if (procCheck.state !== "exited") {
			return { busy: true, reason: procCheck.reason };
		}
		const containerCheck = inspectRunContainers(targetManifest, runDir, options);
		if (containerCheck.state !== "none") {
			return { busy: true, reason: containerCheck.reason };
		}
		// Dead lease with confirmed no active processes or containers: clean up stale lease if not dryRun.
		if (!options.dryRun) {
			try {
				fs.rmSync(leasePath, { force: true });
			} catch {
				return { busy: true, reason: `cannot release dead lease ${entry.name}` };
			}
		}
	}
	return { busy: false };
}

function hasAnyActiveOrUnknownRun(layout, options = {}) {
	const leaseState = checkActiveCacheLeases(layout, options);
	if (leaseState.busy) {
		return { busy: true, reason: leaseState.reason };
	}
	if (!fs.existsSync(layout.runsRoot)) {
		return { busy: false };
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
			return { busy: true, reason: `unowned or invalid run directory ${entry.name}` };
		}
		const elig = evaluateRunEligibility(runDir, mf.manifest, options);
		if (!elig.eligible) {
			return { busy: true, reason: elig.reason };
		}
	}
	return { busy: false };
}

/**
 * Bounded retention for Local CI shared caches (`cache/`) and retained diagnostics/logs.
 * Synchronized with run admission via `cacheLockDir` + active-run leases.
 * Enforces a global byte cap across BOTH `node-modules-v2` snapshots and other
 * cache buckets, reports actual failures and overshoot accurately, and never
 * touches `~/.cache/go-build` (GOCACHE).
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
		cacheMaxBytes,
		totalCacheBytesBefore: 0,
		totalCacheBytesAfter: 0,
		withinCap: true,
		overshootBytes: 0,
		reclaimableBytes: 0,
		reclaimedBytes: 0,
		entries: [],
	};

	const releaseCacheLock = acquireLockDir(layout.cacheLockDir, options);
	try {
		if (fs.existsSync(layout.sharedCacheDir)) {
			try {
				report.totalCacheBytesBefore = measureTreeBytes(layout.sharedCacheDir, options);
			} catch {
				report.totalCacheBytesBefore = 0;
			}
		}

		const activeState = hasAnyActiveOrUnknownRun(layout, { ...options, dryRun });
		if (activeState.busy) {
			report.skipped = true;
			report.skipReason = activeState.reason || "active or indeterminate local-ci run in progress";
			report.totalCacheBytesAfter = report.totalCacheBytesBefore;
			report.overshootBytes = Math.max(0, report.totalCacheBytesAfter - cacheMaxBytes);
			report.withinCap = report.overshootBytes === 0;
			return report;
		}

		const removedPaths = new Set();
		const removeCacheEntry = (rootParent, entryPath, category, reason) => {
			if (removedPaths.has(entryPath)) {
				return 0;
			}
			let bytes = 0;
			try {
				bytes = measureTreeBytes(entryPath, options);
			} catch (err) {
				report.entries.push({ path: entryPath, category, action: "skipped", reason: "containment verification failed", bytes: 0, error: err.message });
				return 0;
			}
			report.reclaimableBytes += bytes;
			if (dryRun) {
				removedPaths.add(entryPath);
				report.entries.push({ path: entryPath, category, action: "would_remove", reason, bytes });
				return bytes;
			}
			try {
				removeDisposableTree(rootParent, entryPath, options);
				removedPaths.add(entryPath);
				report.reclaimedBytes += bytes;
				report.entries.push({ path: entryPath, category, action: "removed", reason, bytes });
				return bytes;
			} catch (err) {
				report.entries.push({ path: entryPath, category, action: "failed", reason, bytes, error: err.message });
				return 0;
			}
		};

		const verifyContainedCacheDir = (rootDir, targetDir, category) => {
			try {
				fs.lstatSync(targetDir);
			} catch (err) {
				if (err && err.code === "ENOENT") {
					return null;
				}
				report.entries.push({ path: targetDir, category, action: "skipped", reason: "containment verification failed", bytes: 0, error: err.message });
				return null;
			}
			try {
				const { targetReal } = assertContainedRealDir(rootDir, targetDir);
				checkNoMountBoundaryInside(targetReal, readMountPoints(options));
				return targetReal;
			} catch (err) {
				report.entries.push({ path: targetDir, category, action: "skipped", reason: "containment verification failed", bytes: 0, error: err.message });
				return null;
			}
		};

		let currentEstimatedBytes = report.totalCacheBytesBefore;
		const evictionPool = [];

		const sharedCacheReal = verifyContainedCacheDir(layout.cacheRoot, layout.sharedCacheDir, "shared-cache");

		// 1. Collect and prune old node-modules-v2 lockfile snapshots per repoSlug/packageManager.
		if (sharedCacheReal) {
			const nmv2Root = path.join(sharedCacheReal, "node-modules-v2");
			const nmv2Real = verifyContainedCacheDir(sharedCacheReal, nmv2Root, "cache-snapshot");
			if (nmv2Real) {
				for (const repoEntry of fs.readdirSync(nmv2Real, { withFileTypes: true })) {
					if (repoEntry.isSymbolicLink() || !repoEntry.isDirectory()) {
						continue;
					}
					const repoReal = verifyContainedCacheDir(nmv2Real, path.join(nmv2Real, repoEntry.name), "cache-snapshot");
					if (!repoReal) {
						continue;
					}
					for (const pmEntry of fs.readdirSync(repoReal, { withFileTypes: true })) {
						if (pmEntry.isSymbolicLink() || !pmEntry.isDirectory()) {
							continue;
						}
						const pmReal = verifyContainedCacheDir(repoReal, path.join(repoReal, pmEntry.name), "cache-snapshot");
						if (!pmReal) {
							continue;
						}
						const completeSnapshots = [];
						for (const item of fs.readdirSync(pmReal, { withFileTypes: true })) {
							if (item.isSymbolicLink() || !item.isDirectory()) {
								continue;
							}
							const full = path.join(pmReal, item.name);
							const st = fs.lstatSync(full);
							if (st.isSymbolicLink() || !st.isDirectory()) {
								continue;
							}
							if (item.name.includes(".staging-") || item.name.endsWith(".publish-lock")) {
								if (nowMs - st.mtimeMs > 24 * 60 * 60 * 1000) {
									currentEstimatedBytes -= removeCacheEntry(sharedCacheReal, full, "cache-staging", "abandoned staging/lock entry older than 24h");
								}
								continue;
							}
							completeSnapshots.push({ parent: sharedCacheReal, full, mtimeMs: st.mtimeMs });
						}
						completeSnapshots.sort((a, b) => b.mtimeMs - a.mtimeMs);
						for (const stale of completeSnapshots.slice(retainSnapshots)) {
							currentEstimatedBytes -= removeCacheEntry(sharedCacheReal, stale.full, "cache-snapshot", `exceeds retain count (${retainSnapshots})`);
						}
						for (const retained of completeSnapshots.slice(0, retainSnapshots)) {
							evictionPool.push({
								parent: retained.parent,
								path: retained.full,
								category: "cache-snapshot",
								mtimeMs: retained.mtimeMs,
							});
						}
					}
				}
			}
		}

		// 2. Collect and prune aged sub-caches (remote-workflows, dtu, npm-cache, playwright, toolcache).
		const cutoffMs = nowMs - cacheRetainDays * 24 * 60 * 60 * 1000;
		if (sharedCacheReal) {
			for (const bucket of fs.readdirSync(sharedCacheReal, { withFileTypes: true })) {
				if (bucket.isSymbolicLink() || !bucket.isDirectory() || bucket.name === "node-modules-v2") {
					continue;
				}
				const bucketPath = path.join(sharedCacheReal, bucket.name);
				const st = fs.lstatSync(bucketPath);
				if (st.isSymbolicLink() || !st.isDirectory()) {
					continue;
				}
				if (st.mtimeMs < cutoffMs) {
					currentEstimatedBytes -= removeCacheEntry(
						sharedCacheReal,
						bucketPath,
						"shared-cache",
						`older than ${cacheRetainDays}d retention`,
					);
				} else {
					evictionPool.push({
						parent: sharedCacheReal,
						path: bucketPath,
						category: "shared-cache",
						mtimeMs: st.mtimeMs,
					});
				}
			}
		}

		// 3. Global byte cap across ALL shared cache entries (including node-modules-v2).
		if (currentEstimatedBytes > cacheMaxBytes) {
			evictionPool.sort((a, b) => a.mtimeMs - b.mtimeMs);
			for (const candidate of evictionPool) {
				if (currentEstimatedBytes <= cacheMaxBytes) {
					break;
				}
				const freed = removeCacheEntry(
					candidate.parent,
					candidate.path,
					candidate.category,
					`shared cache exceeds global cap (${cacheMaxBytes} bytes)`,
				);
				currentEstimatedBytes -= freed;
			}
		}

		// Measure actual remaining sharedCacheDir bytes after non-dryRun pruning so failed removals
		// never underreport overshoot.
		if (!dryRun && sharedCacheReal) {
			try {
				report.totalCacheBytesAfter = measureTreeBytes(sharedCacheReal, options);
			} catch {
				report.totalCacheBytesAfter = Math.max(0, report.totalCacheBytesBefore - report.reclaimedBytes);
			}
		} else {
			report.totalCacheBytesAfter = Math.max(0, report.totalCacheBytesBefore - report.reclaimableBytes);
		}
		report.overshootBytes = Math.max(0, report.totalCacheBytesAfter - cacheMaxBytes);
		report.withinCap = report.overshootBytes === 0;

		// 4. Prune retained diagnostics exceeding logRetainRuns or older than logRetainDays.
		const retainedDiagReal = verifyContainedCacheDir(layout.logDir, layout.retainedDiagnosticsDir, "retained-diagnostics");
		if (retainedDiagReal) {
			const diagCutoff = nowMs - logRetainDays * 24 * 60 * 60 * 1000;
			const diagRuns = fs
				.readdirSync(retainedDiagReal, { withFileTypes: true })
				.filter((e) => !e.isSymbolicLink() && e.isDirectory())
				.map((e) => {
					const full = path.join(retainedDiagReal, e.name);
					const st = fs.lstatSync(full);
					return st.isSymbolicLink() || !st.isDirectory() ? null : { full, mtimeMs: st.mtimeMs };
				})
				.filter(Boolean)
				.sort((a, b) => b.mtimeMs - a.mtimeMs);
			diagRuns.forEach((entry, idx) => {
				const reasons = [];
				if (idx >= logRetainRuns) {
					reasons.push(`exceeds ${logRetainRuns}-run limit`);
				}
				if (entry.mtimeMs < diagCutoff) {
					reasons.push(`older than ${logRetainDays}d limit`);
				}
				if (reasons.length > 0) {
					removeCacheEntry(
						retainedDiagReal,
						entry.full,
						"retained-diagnostics",
						`retained diagnostics ${reasons.join(" and ")}`,
					);
				}
			});
		}

		return report;
	} finally {
		releaseCacheLock();
	}
}

const RUNNER_EPHEMERAL_FILES = new Set([".runner", ".credentials", ".credentials_rsaparams"]);

function hashFileSha256(filePath) {
	return crypto.createHash("sha256").update(fs.readFileSync(filePath)).digest("hex");
}

function walkRunnerSeedTree(seedReal, options = {}, onEntry) {
	const rootStat = fs.lstatSync(seedReal);
	const mountPoints = options.mountPoints ?? readMountPoints(options);
	checkNoMountBoundaryInside(seedReal, mountPoints);
	const stack = [seedReal];
	while (stack.length > 0) {
		const current = stack.pop();
		const entries = fs.readdirSync(current, { withFileTypes: true });
		for (const entry of entries) {
			const full = path.join(current, entry.name);
			const st = fs.lstatSync(full);
			if (st.dev !== rootStat.dev) {
				throw new Error(`runner seed crosses mount boundary: ${full}`);
			}
			const rel = path.relative(seedReal, full).split(path.sep).join("/");
			if (RUNNER_EPHEMERAL_FILES.has(path.basename(full))) {
				throw new Error(`runner seed contains disallowed credential file: ${rel}`);
			}
			if (st.isSymbolicLink()) {
				const linkTarget = fs.readlinkSync(full);
				const resolved = path.resolve(path.dirname(full), linkTarget);
				if (!isSubPath(seedReal, resolved)) {
					throw new Error(`runner seed symlink escapes seed root: ${rel} -> ${linkTarget}`);
				}
				onEntry({ kind: "symlink", full, rel, linkTarget });
			} else if (st.isDirectory()) {
				checkNoMountBoundaryInside(full, mountPoints);
				onEntry({ kind: "dir", full, rel });
				stack.push(full);
			} else if (st.isFile()) {
				onEntry({ kind: "file", full, rel });
			} else {
				throw new Error(`runner seed contains unsupported file type: ${rel}`);
			}
		}
	}
}

function buildRunnerSeedManifest(seedReal, metadata, options = {}) {
	const files = {};
	const symlinks = {};
	walkRunnerSeedTree(seedReal, options, (entry) => {
		if (entry.kind === "file") {
			if (entry.rel === RUNNER_SEED_MANIFEST_NAME) {
				return;
			}
			files[entry.rel] = hashFileSha256(entry.full);
		} else if (entry.kind === "symlink") {
			symlinks[entry.rel] = entry.linkTarget;
		}
	});
	return {
		version: RUNNER_SEED_MANIFEST_VERSION,
		sourceImage: metadata.sourceImage,
		imageId: metadata.imageId,
		createdAt: metadata.createdAt,
		files,
		symlinks,
	};
}

/**
 * Verify layout.runnerSeedDir is a real directory under cacheRoot and matches
 * the immutable SHA-256 manifest in .ao-runner-seed.json before copying into a run.
 */
export function verifyTrustedRunnerSeed(layout, options = {}) {
	try {
		fs.lstatSync(layout.runnerSeedDir);
	} catch (err) {
		if (err && err.code === "ENOENT") {
			return { status: "missing" };
		}
		throw err;
	}

	const { targetReal: seedReal } = assertContainedRealDir(layout.cacheRoot, layout.runnerSeedDir);
	const mountPoints = options.mountPoints ?? readMountPoints(options);
	checkNoMountBoundaryInside(seedReal, mountPoints);

	for (const req of [".seeded", "run.sh", RUNNER_SEED_MANIFEST_NAME]) {
		const reqPath = path.join(seedReal, req);
		let st;
		try {
			st = fs.lstatSync(reqPath);
		} catch {
			throw new Error(`runner seed missing required file ${req}`);
		}
		if (st.isSymbolicLink() || !st.isFile()) {
			throw new Error(`runner seed entry is not a regular file: ${req}`);
		}
	}

	const manifest = JSON.parse(fs.readFileSync(path.join(seedReal, RUNNER_SEED_MANIFEST_NAME), "utf8"));
	if (
		!manifest ||
		manifest.version !== RUNNER_SEED_MANIFEST_VERSION ||
		typeof manifest.imageId !== "string" ||
		!manifest.imageId ||
		!manifest.files ||
		typeof manifest.files !== "object" ||
		!manifest.symlinks ||
		typeof manifest.symlinks !== "object"
	) {
		throw new Error("runner seed integrity manifest is malformed");
	}
	if (options.expectedImageId && manifest.imageId !== options.expectedImageId) {
		throw new Error(`runner seed image mismatch: expected ${options.expectedImageId}, got ${manifest.imageId}`);
	}

	const seenFiles = new Set();
	const seenSymlinks = new Set();
	walkRunnerSeedTree(seedReal, { mountPoints }, (entry) => {
		if (entry.kind === "file") {
			if (entry.rel === RUNNER_SEED_MANIFEST_NAME) {
				return;
			}
			if (!Object.prototype.hasOwnProperty.call(manifest.files, entry.rel)) {
				throw new Error(`runner seed contains unexpected unverified file: ${entry.rel}`);
			}
			const digest = hashFileSha256(entry.full);
			if (digest !== manifest.files[entry.rel]) {
				throw new Error(`runner seed integrity digest mismatch for ${entry.rel}`);
			}
			seenFiles.add(entry.rel);
		} else if (entry.kind === "symlink") {
			if (!Object.prototype.hasOwnProperty.call(manifest.symlinks, entry.rel)) {
				throw new Error(`runner seed contains unexpected symlink: ${entry.rel}`);
			}
			if (entry.linkTarget !== manifest.symlinks[entry.rel]) {
				throw new Error(`runner seed symlink target mismatch for ${entry.rel}`);
			}
			seenSymlinks.add(entry.rel);
		}
	});

	for (const expected of Object.keys(manifest.files)) {
		if (!seenFiles.has(expected)) {
			throw new Error(`runner seed missing manifested file: ${expected}`);
		}
	}
	for (const expectedLink of Object.keys(manifest.symlinks)) {
		if (!seenSymlinks.has(expectedLink)) {
			throw new Error(`runner seed missing manifested symlink: ${expectedLink}`);
		}
	}

	return { status: "valid", seedReal, manifest };
}

function defaultInspectDockerImageId(image) {
	return execFileSync("docker", ["image", "inspect", "--format", "{{.Id}}", image], {
		encoding: "utf8",
		stdio: ["pipe", "pipe", "pipe"],
	}).trim();
}

function defaultExtractRunnerTree(sourceImage, destDir) {
	const tmpName = `ao-local-ci-seed-${process.pid}-${crypto.randomBytes(3).toString("hex")}`;
	execFileSync("docker", ["create", "--name", tmpName, "--entrypoint", "true", sourceImage], {
		stdio: ["pipe", "pipe", "pipe"],
	});
	try {
		execFileSync("docker", ["cp", `${tmpName}:/home/runner/.`, `${destDir}/`], {
			stdio: ["pipe", "pipe", "pipe"],
		});
	} finally {
		try {
			execFileSync("docker", ["rm", "-f", tmpName], { stdio: ["pipe", "pipe", "pipe"] });
		} catch {
			// Best-effort cleanup of temp seed container.
		}
	}
}

function setRunnerStagingPermissions(stagingReal) {
	const stack = [stagingReal];
	while (stack.length > 0) {
		const current = stack.pop();
		for (const entry of fs.readdirSync(current, { withFileTypes: true })) {
			const full = path.join(current, entry.name);
			const st = fs.lstatSync(full);
			if (st.isSymbolicLink()) {
				continue;
			}
			if (st.isDirectory()) {
				fs.chmodSync(full, 0o777);
				stack.push(full);
			} else if (st.isFile()) {
				fs.chmodSync(full, 0o755);
			}
		}
	}
}

/**
 * Bootstrap layout.runnerSeedDir directly from a trusted runner image (never from a
 * job-writable runDir workspace) and record its immutable SHA-256 manifest.
 */
export function bootstrapTrustedRunnerSeed(layout, options = {}) {
	fs.mkdirSync(layout.cacheRoot, { recursive: true, mode: 0o700 });
	const cacheRootStat = fs.lstatSync(layout.cacheRoot);
	if (!cacheRootStat.isDirectory() || cacheRootStat.isSymbolicLink()) {
		throw new Error(`cacheRoot is not a real directory: ${layout.cacheRoot}`);
	}
	const cacheReal = fs.realpathSync(layout.cacheRoot);

	const sourceImage = options.seedImage ?? options.runnerImage ?? SCOPED_CLEANUP_IMAGE_FALLBACKS[0];
	const inspectImageId = options.inspectImageId ?? defaultInspectDockerImageId;
	const imageId = inspectImageId(sourceImage);
	if (!imageId) {
		throw new Error(`unable to resolve trusted image id for ${sourceImage}`);
	}

	const release = acquireLockDir(layout.runnerLockDir, options);
	let staging = null;
	try {
		try {
			const existing = verifyTrustedRunnerSeed(layout, { ...options, expectedImageId: imageId });
			if (existing.status === "valid") {
				return { bootstrapped: false, reused: true, imageId };
			}
		} catch (verifyErr) {
			// Refuse to overwrite or follow a symlinked runnerSeedDir.
			let seedStat = null;
			try {
				seedStat = fs.lstatSync(layout.runnerSeedDir);
			} catch {
				seedStat = null;
			}
			if (seedStat && seedStat.isSymbolicLink()) {
				throw verifyErr;
			}
		}

		staging = path.join(cacheReal, `.runner-seed.staging-${process.pid}-${crypto.randomBytes(3).toString("hex")}`);
		fs.mkdirSync(staging, { recursive: true, mode: 0o700 });
		const stagingReal = fs.realpathSync(staging);

		const extract = options.extractRunnerTree ?? defaultExtractRunnerTree;
		extract(sourceImage, stagingReal, options);

		for (const ephemeral of RUNNER_EPHEMERAL_FILES) {
			fs.rmSync(path.join(stagingReal, ephemeral), { force: true });
		}
		const configShPath = path.join(stagingReal, "config.sh");
		if (fs.existsSync(configShPath) && !fs.lstatSync(configShPath).isSymbolicLink()) {
			const configSh = fs.readFileSync(configShPath, "utf8");
			const patched = configSh.replace(/# Check dotnet Core.*?^fi$/ms, "# Dependency checks removed for container injection");
			if (patched !== configSh) {
				fs.writeFileSync(configShPath, patched);
			}
		}
		setRunnerStagingPermissions(stagingReal);
		fs.writeFileSync(path.join(stagingReal, ".seeded"), new Date().toISOString(), { mode: 0o644 });

		const seedManifest = buildRunnerSeedManifest(
			stagingReal,
			{ sourceImage, imageId, createdAt: new Date().toISOString() },
			options,
		);
		writeJsonAtomic(path.join(stagingReal, RUNNER_SEED_MANIFEST_NAME), seedManifest, 0o644);

		if (fs.existsSync(layout.runnerSeedDir)) {
			verifyTreeContainment(layout.cacheRoot, layout.runnerSeedDir, options);
			fs.rmSync(layout.runnerSeedDir, { recursive: true, force: true });
		}
		fs.renameSync(stagingReal, layout.runnerSeedDir);
		staging = null;

		return {
			bootstrapped: true,
			reused: false,
			imageId,
			fileCount: Object.keys(seedManifest.files).length,
		};
	} finally {
		if (staging) {
			try {
				fs.rmSync(staging, { recursive: true, force: true });
			} catch {
				// Best-effort cleanup of failed staging directory.
			}
		}
		release();
	}
}

export function workflowUsesContainerJobs(repoRoot, args = []) {
	const workflowsDir = path.join(repoRoot, ".github", "workflows");
	const files = [];
	for (let i = 0; i < args.length; i++) {
		const arg = args[i];
		let target = null;
		if (arg === "--workflow" && args[i + 1]) {
			target = args[++i];
		} else if (arg.startsWith("--workflow=")) {
			target = arg.slice("--workflow=".length);
		}
		if (target) {
			const direct = path.resolve(repoRoot, target);
			if (fs.existsSync(direct)) {
				files.push(direct);
			} else {
				const inDir = path.join(workflowsDir, target);
				if (fs.existsSync(inDir)) {
					files.push(inDir);
				}
			}
		}
	}
	if (files.length === 0 && fs.existsSync(workflowsDir)) {
		for (const entry of fs.readdirSync(workflowsDir, { withFileTypes: true })) {
			if ((entry.name.endsWith(".yml") || entry.name.endsWith(".yaml")) && entry.isFile()) {
				files.push(path.join(workflowsDir, entry.name));
			}
		}
	}
	const containerPattern = /^[ \t]{4,}container:[ \t]*(?:#.*|\S.*)?$/m;
	return files.some((file) => {
		try {
			return containerPattern.test(fs.readFileSync(file, "utf8"));
		} catch {
			return false;
		}
	});
}

/**
 * Verify cacheRoot/runner against its immutable SHA-256 manifest, then copy
 * it to runDir using independent inodes (`cp -a --reflink=auto`, falling back
 * to `fs.cpSync`). Never uses hardlinks (`cp -al`) and never reads from runDir.
 */
export function prepareRunnerSeedInRun(layout, runDir, options = {}) {
	const targetRunner = path.join(runDir, "runner");
	const release = acquireLockDir(layout.runnerLockDir, options);
	try {
		const check = verifyTrustedRunnerSeed(layout, options);
		if (check.status !== "valid") {
			return false;
		}
		const verifiedSeed = check.seedReal;
		fs.mkdirSync(targetRunner, { recursive: true, mode: 0o777 });
		try {
			execFileSync("cp", ["-a", "--reflink=auto", `${verifiedSeed}/.`, targetRunner], { stdio: ["pipe", "pipe", "pipe"] });
			return true;
		} catch {
			fs.rmSync(targetRunner, { recursive: true, force: true });
			fs.mkdirSync(targetRunner, { recursive: true, mode: 0o777 });
			fs.cpSync(verifiedSeed, targetRunner, { recursive: true, force: true, verbatimSymlinks: true });
			return true;
		}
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

	const runnerImage = ensureUidAlignedRunnerImage(repoRoot, { ...options, env });
	const hasUnverifiedLegacySeed =
		fs.existsSync(layout.runnerSeedDir) && !fs.existsSync(path.join(layout.runnerSeedDir, RUNNER_SEED_MANIFEST_NAME));
	const shouldBootstrapSeed =
		Boolean(options.extractRunnerTree) ||
		options.bootstrapRunnerSeed === true ||
		env.LOCAL_CI_BOOTSTRAP_RUNNER_SEED === "1" ||
		(!options.spawnChild &&
			!env.AO_LOCAL_CI_BIN?.trim() &&
			Boolean(runnerImage) &&
			(hasUnverifiedLegacySeed || workflowUsesContainerJobs(repoRoot, args)));
	if (shouldBootstrapSeed) {
		bootstrapTrustedRunnerSeed(layout, {
			...options,
			seedImage: options.seedImage ?? runnerImage ?? SCOPED_CLEANUP_IMAGE_FALLBACKS[0],
		});
	}

	const runId = buildRunId();
	const runDir = path.join(layout.runsRoot, runId);
	const procInfo = readProcessStartTimeTicks(process.pid, options);
	const pidNamespace = readPidNamespace(options);
	const manifestPath = path.join(runDir, RUN_MANIFEST_NAME);
	const manifest = {
		version: RUN_MANIFEST_VERSION,
		runId,
		pid: process.pid,
		pidStartTimeTicks: procInfo.startTimeTicks ?? null,
		pidNamespace,
		pgid: null,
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

	// Atomically persist ownership before fallible admission setup, and roll back any partial runDir on failure.
	const releaseAdmissionLock = acquireLockDir(layout.cacheLockDir, options);
	try {
		fs.mkdirSync(runDir, { recursive: true, mode: 0o700 });
		writeJsonAtomic(manifestPath, manifest);
		try {
			fs.symlinkSync(layout.sharedCacheDir, path.join(runDir, "cache"));
			(options.prepareRunnerSeedInRun ?? prepareRunnerSeedInRun)(layout, runDir, options);
			registerRunLeaseFile(layout, manifest);
		} catch (err) {
			try {
				removeDisposableTree(layout.runsRoot, runDir, { ...options, expectedRunId: runId });
			} catch {
				// Ownership manifest was written first, so deferred GC can recover runDir if rollback fails.
			}
			try {
				removeRunLeaseFile(layout, runId);
			} catch {
				// Best-effort lease cleanup.
			}
			throw err;
		}
	} finally {
		releaseAdmissionLock();
	}

	const childEnv = {
		...env,
		AO_LOCAL_CI_RUN_ID: runId,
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
		// Verify positive termination of all owned descendants and containers BEFORE
		// marking exitedAt or deleting runDir.
		const procCheck = inspectOwnedProcesses(manifest, runDir, { ...options, ignorePid: process.pid });
		if (procCheck.state !== "exited") {
			manifest.status = "active_descendants";
			manifest.exitCode = code;
			manifest.cleanupError = `retained workspace: ${procCheck.reason}`;
			try {
				writeJsonAtomic(manifestPath, manifest);
			} catch {
				// Best-effort manifest persistence.
			}
			console.error(`[local-ci] Warning: retaining workspace ${runId} (${procCheck.reason}).`);
			return false;
		}

		const containerCheck = inspectRunContainers(manifest, runDir, options);
		if (containerCheck.state === "unknown") {
			manifest.status = statusLabel;
			manifest.exitCode = code;
			manifest.cleanupError = `retained workspace: ${containerCheck.reason}`;
			try {
				writeJsonAtomic(manifestPath, manifest);
			} catch {
				// Best-effort.
			}
			console.error(`[local-ci] Warning: retaining workspace ${runId} (${containerCheck.reason}).`);
			return false;
		}
		if (containerCheck.state === "active") {
			if (signalReceived) {
				try {
					removeDeadRunContainers(containerCheck.activeContainers, options);
				} catch (rmErr) {
					manifest.status = statusLabel;
					manifest.exitCode = code;
					manifest.cleanupError = `container teardown failed: ${rmErr.message}`;
					writeJsonAtomic(manifestPath, manifest);
					console.error(`[local-ci] Warning: retaining workspace ${runId} (container teardown failed: ${rmErr.message}).`);
					return false;
				}
				const recheck = inspectRunContainers(manifest, runDir, options);
				if (recheck.state !== "none") {
					manifest.status = statusLabel;
					manifest.exitCode = code;
					manifest.cleanupError = `retained workspace: ${recheck.reason}`;
					writeJsonAtomic(manifestPath, manifest);
					console.error(`[local-ci] Warning: retaining workspace ${runId} (${recheck.reason}).`);
					return false;
				}
			} else {
				manifest.status = statusLabel;
				manifest.exitCode = code;
				manifest.cleanupError = `retained workspace: ${containerCheck.reason}`;
				writeJsonAtomic(manifestPath, manifest);
				console.error(`[local-ci] Warning: retaining workspace ${runId} (${containerCheck.reason}).`);
				return false;
			}
		}

		try {
			removeDeadRunContainers(containerCheck.allContainers, options);
		} catch (rmErr) {
			manifest.status = statusLabel;
			manifest.exitCode = code;
			manifest.cleanupError = `dead container cleanup failed: ${rmErr.message}`;
			writeJsonAtomic(manifestPath, manifest);
			console.error(`[local-ci] Warning: retaining workspace ${runId} (${manifest.cleanupError}).`);
			return false;
		}

		manifest.exitedAt = new Date().toISOString();
		manifest.status = statusLabel;
		manifest.exitCode = code;
		manifest.cleanupError = null;
		writeJsonAtomic(manifestPath, manifest);

		try {
			const diagSummary = retainRunDiagnosticsIfNeeded(
				manifestPath,
				manifest,
				runDir,
				path.join(layout.retainedDiagnosticsDir, runId),
				{ ...options, retainedRoot: layout.logDir },
			);
			const bytes = measureTreeBytes(runDir, options);
			removeDisposableTree(layout.runsRoot, runDir, { ...options, expectedRunId: runId });
			removeRunLeaseFile(layout, runId);
			console.error(
				`[local-ci] Reclaimed workspace ${runId} (${bytes} bytes; retained ${diagSummary.retainedFiles} diagnostic file(s)).`,
			);
			return true;
		} catch (err) {
			manifest.cleanupError = err.message;
			try {
				writeJsonAtomic(manifestPath, manifest);
			} catch {
				// Best-effort.
			}
			console.error(`[local-ci] Warning: failed to clean workspace ${runDir}: ${err.message}`);
			return false;
		}
	};

	let cleanedUp = false;
	try {
		exitCode = await new Promise((resolve) => {
			child = spawnChild(bin, binArgs, {
				cwd: repoRoot,
				env: childEnv,
				stdio: "inherit",
				detached: process.platform !== "win32",
			});
			if (Number.isInteger(child?.pid) && child.pid > 0) {
				manifest.childPid = child.pid;
				manifest.pgid = child.pid;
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
					if (process.platform !== "win32" && Number.isInteger(child?.pid) && child.pid > 0) {
						try {
							process.kill(-child.pid, sigName);
						} catch {
							child?.kill(sigName);
						}
					} else {
						child?.kill(sigName);
					}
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
		cleanedUp = finalizeWorkspace(finalStatus, exitCode);
		if (cleanedUp) {
			pruneSharedCaches({ ...options, env, layout, dryRun: false });
		}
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
				console.log(`Local CI shared cache root: ${cacheReport.cacheRoot} (before=${cacheReport.totalCacheBytesBefore} bytes, after=${cacheReport.totalCacheBytesAfter} bytes, cap=${cacheReport.cacheMaxBytes} bytes, withinCap=${cacheReport.withinCap}, overshootBytes=${cacheReport.overshootBytes}, goBuildCacheSeparate=true)`);
				if (cacheReport.skipped) {
					console.log(`  cache prune skipped: ${cacheReport.skipReason}`);
				} else {
					console.log(`  reclaimableBytes=${cacheReport.reclaimableBytes} reclaimedBytes=${cacheReport.reclaimedBytes}`);
				}
			}
		}
		return runsReport.entries.some((e) => e.action === "failed") ? 1 : 0;
	}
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
