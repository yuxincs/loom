import { existsSync, readdirSync } from 'node:fs';
import { dirname, isAbsolute, join } from 'node:path';

const { LOOM_TEST_ROOT: directory, LOOM_TEST_URL: url, LOOM_E2E_BINARY: binary } = process.env;
if (!directory || !isAbsolute(directory) || !existsSync(join(directory, '.test-only')) ||
    !binary || !isAbsolute(binary) || !existsSync(join(dirname(binary), '.test-only')) ||
    !url || !/^http:\/\/127\.0\.0\.1:[1-9]\d{0,4}$/.test(url) || new URL(url).origin !== url) {
  throw new Error('Run web tests via the Loom e2e harness with an isolated loopback library');
}

export const root = directory;
export const build = dirname(binary);
export const origin = url;
// Go stages only reviewed synthetic files. Discover them here so adding
// a fixture does not require maintaining another list in the driver.
const uploads = join(root, 'uploads');
const files = readdirSync(uploads, { withFileTypes: true })
  .filter(entry => entry.isFile())
  .map(entry => entry.name);
const sources = files.filter(file => file !== 'scan.png');
type Documents = Record<string, number>;

export function uploadPath(file: string) {
  if (!files.includes(file)) throw new Error('Unknown upload fixture');
  return join(uploads, file);
}

export function checkedIds(documents: Documents): Documents {
  const ids = sources.map(file => documents[file.slice(0, file.lastIndexOf('.'))]);
  if (!sources.length || Object.keys(documents).length !== sources.length || new Set(ids).size !== sources.length ||
      !ids.every(id => Number.isSafeInteger(id) && id > 0)) {
    throw new Error('Missing or invalid document IDs after shared setup');
  }
  return documents;
}

export type Input =
  | { action: 'start'; ids: Documents }
  | { action: 'relaunch' | 'read' | 'reprocess' | 'duplicates' | 'inspectScan' | 'checkDuplicate' | 'deleteCreated' }
  | { action: 'search'; query: string }
  | { action: 'open'; document: string }
  | { action: 'collect' | 'checkCollection' | 'deleteCollection'; name: string }
  | { action: 'createCollection'; name: string; description: string }
  | { action: 'page'; number: number }
  | { action: 'upload'; file: string; title: string }
  | { action: 'merge'; documents: string[] }
  | { action: 'editPages'; order: number[] };

type Reply = { done: true } | { seq: number; scenario: string; input: Input };
type Observations = Record<string, unknown>;

// Keep the private controller URL in the test runner, outside the browser.
// Go compares the observations before sending the next action.
export async function drive(perform: (scenario: string, input: Input) => Promise<Observations>) {
  const endpoint = process.env.LOOM_DRIVER_URL;
  const match = endpoint?.match(/^http:\/\/127\.0\.0\.1:([1-9]\d{0,4})\/([A-Za-z0-9_-]+)\/web$/);
  if (!endpoint || !match || Number(match[1]) > 65535) {
    throw new Error('Missing or invalid loopback controller for the Loom web driver');
  }

  let result: Observations = {};
  for (let seq = 0; ; seq++) {
    const response = await fetch(endpoint, {
      method: 'POST', redirect: 'error', signal: AbortSignal.timeout(60_000),
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ seq, result }),
    });
    if (response.status !== 200) {
      const reason = (await response.text()).replaceAll(match[2], '[redacted]');
      throw new Error(`Loom controller rejected step ${seq} (${response.status}): ${reason}`);
    }
    const reply = await response.json() as Reply;
    if ('done' in reply && reply.done === true) return;
    if (!('seq' in reply) || reply.seq !== seq + 1) {
      throw new Error(`Expected Loom controller command ${seq + 1}`);
    }
    result = await perform(reply.scenario, reply.input);
  }
}
