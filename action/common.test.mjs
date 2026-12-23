import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { beforeEach, test } from "node:test";

import { recordCredentials, restoreCredentials, snapshotCredentials, workDir } from "./common.mjs";

let home, config, netrc;

beforeEach(() => {
  home = fs.mkdtempSync(path.join(os.tmpdir(), "xilo-action-"));
  process.env.HOME = home;
  process.env.RUNNER_TEMP = path.join(home, "temp");
  delete process.env.XDG_CONFIG_HOME;
  config = path.join(home, ".config", "xilo", "config.yaml");
  netrc = path.join(home, ".netrc");
  fs.mkdirSync(path.dirname(config), { recursive: true });
  fs.mkdirSync(workDir(), { recursive: true });
});

function act() {
  const before = snapshotCredentials();
  fs.writeFileSync(config, "token: secret\n");
  fs.appendFileSync(netrc, "machine cache login xilo password secret\n");
  recordCredentials(before);
}

test("files the action created are removed", () => {
  act();
  restoreCredentials();
  assert.equal(fs.existsSync(config), false);
  assert.equal(fs.existsSync(netrc), false);
  assert.deepEqual(fs.readdirSync(workDir()), []);
});

test("files that were there get their contents back", () => {
  fs.writeFileSync(config, "token: mine\n");
  fs.writeFileSync(netrc, "machine other login me password mine\n", { mode: 0o600 });
  act();
  restoreCredentials();
  assert.equal(fs.readFileSync(config, "utf8"), "token: mine\n");
  assert.equal(fs.readFileSync(netrc, "utf8"), "machine other login me password mine\n");
  assert.equal(fs.statSync(netrc).mode & 0o777, 0o600);
});

test("a file changed after the action wrote it is left alone", () => {
  act();
  fs.appendFileSync(netrc, "machine later login me password mine\n");
  restoreCredentials();
  assert.match(fs.readFileSync(netrc, "utf8"), /machine later/);
  assert.equal(fs.existsSync(config), false);
});

test("a job that uses the action twice is left as it was before the first", () => {
  fs.writeFileSync(netrc, "machine other login me password mine\n");
  act();
  act();
  restoreCredentials();
  restoreCredentials();
  assert.equal(fs.readFileSync(netrc, "utf8"), "machine other login me password mine\n");
  assert.equal(fs.existsSync(config), false);
});

test("an absolute XDG_CONFIG_HOME is where the profile lives", () => {
  process.env.XDG_CONFIG_HOME = path.join(home, "xdg");
  config = path.join(home, "xdg", "xilo", "config.yaml");
  fs.mkdirSync(path.dirname(config), { recursive: true });
  act();
  restoreCredentials();
  assert.equal(fs.existsSync(config), false);
});

test("nothing to restore when the action never ran", () => {
  fs.writeFileSync(netrc, "machine other\n");
  restoreCredentials();
  assert.equal(fs.readFileSync(netrc, "utf8"), "machine other\n");
});
