import { existsSync, readFileSync } from 'node:fs';
import { isAbsolute, join } from 'node:path';

export type Step =
  | { action: 'search'; query: string; document: string; snippet: string }
  | { action: 'open' | 'checkDuplicate'; document: string }
  | { action: 'read'; text: string; image?: string }
  | { action: 'collect' | 'deleteCollection'; name: string }
  | { action: 'checkCollection'; name: string; document: string }
  | { action: 'relaunch' | 'reprocess' | 'deleteCreated' }
  | { action: 'page'; number: number }
  | { action: 'upload' | 'repeatUpload'; title: string }
  | { action: 'merge'; documents: string[]; title: string }
  | { action: 'editPages'; order: number[]; title: string };

type Plan = {
  documents: Record<string, number>;
  scenarios: { name: string; steps: Step[] }[];
};

const { LOOM_TEST_ROOT: directory, LOOM_TEST_URL: url } = process.env;
if (!directory || !isAbsolute(directory) || !existsSync(join(directory, '.test-only')) ||
    !url || !/^http:\/\/127\.0\.0\.1:[1-9]\d{0,4}$/.test(url) || new URL(url).origin !== url) {
  throw new Error('Run web tests via the Loom e2e harness with an isolated loopback library');
}

export const root = directory;
export const origin = url;
export const plan: Plan = JSON.parse(readFileSync(join(root, 'plan.json'), 'utf8'));
if (!plan.scenarios.length || plan.scenarios.some(({ steps }) => !steps.length)) {
  throw new Error('The shared Loom test plan must contain nonempty scenarios');
}
