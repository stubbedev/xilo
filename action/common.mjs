import { createHash } from "node:crypto";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";

export function input(name) {
  return (process.env[`INPUT_${name.replaceAll(" ", "_").toUpperCase()}`] ?? "").trim();
}

export function saveState(name, value) {
  fs.appendFileSync(process.env.GITHUB_STATE, `${name}=${value}\n`);
}

export function state(name) {
  return process.env[`STATE_${name}`] ?? "";
}

export function workDir() {
  return path.join(process.env.RUNNER_TEMP, "xilo");
}

// Where `xilo login` and `xilo use` write the token.
function credentialFiles() {
  const xdg = process.env.XDG_CONFIG_HOME ?? "";
  const config = path.isAbsolute(xdg) ? xdg : path.join(os.homedir(), ".config");
  return [path.join(config, "xilo", "config.yaml"), path.join(os.homedir(), ".netrc")];
}

function read(file) {
  try {
    return fs.readFileSync(file);
  } catch (err) {
    if (err.code === "ENOENT") {
      return null;
    }
    throw err;
  }
}

const digest = (data) => data && createHash("sha256").update(data).digest("hex");

const snapshotFile = () => path.join(workDir(), "credentials.json");

// The credentials as they were before this action touched them, so the post
// step can put them back: a self-hosted runner keeps its home between jobs. A
// second use in the same job looks past what the first one wrote.
export function snapshotCredentials() {
  const earlier = JSON.parse(read(snapshotFile()) ?? "[]");
  return credentialFiles().map((file) => {
    const now = read(file);
    const ours = earlier.find((e) => e.file === file && e.written === digest(now));
    return { file, before: ours ? ours.before : (now?.toString("base64") ?? null) };
  });
}

export function recordCredentials(snapshot) {
  const written = snapshot.map((s) => ({ ...s, written: digest(read(s.file)) }));
  fs.writeFileSync(snapshotFile(), JSON.stringify(written), { mode: 0o600 });
}

export function restoreCredentials() {
  const saved = read(snapshotFile());
  if (saved === null) {
    return;
  }
  for (const { file, before, written } of JSON.parse(saved)) {
    const now = read(file);
    if (now === null || now.toString("base64") === before) {
      continue;
    }
    if (digest(now) !== written) {
      console.log(`::warning::${file} was changed after xilo wrote it; leaving it as it is`);
    } else if (before === null) {
      fs.rmSync(file);
    } else {
      fs.writeFileSync(file, Buffer.from(before, "base64"));
    }
  }
  fs.rmSync(snapshotFile());
}

export function fail(message) {
  console.log(`::error::${message}`);
  process.exitCode = 1;
}

export const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
