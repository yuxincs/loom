import { defineConfig } from '@playwright/test';
import { join } from 'node:path';
import { origin, root } from './harness.js';

export default defineConfig({
  testDir: '.',
  testMatch: '*.spec.ts',
  workers: 1,
  forbidOnly: true,
  reporter: 'list',
  timeout: 90_000,
  expect: { timeout: 15_000 },
  outputDir: join(root, 'playwright-results'),
  use: {
    baseURL: origin,
    channel: 'chrome',
    actionTimeout: 15_000,
    locale: 'en-US',
    viewport: { width: 1280, height: 900 },
    serviceWorkers: 'block',
    screenshot: 'only-on-failure',
    launchOptions: { args: ['--no-proxy-server', '--disable-background-networking'] },
  },
});
