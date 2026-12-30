// Build the actual public docs and frontend inside the temporary module, without
// touching a developer's live frontend/dist, generated clients, or .env files.
import { cpSync, existsSync, mkdirSync, symlinkSync } from 'node:fs';
import { execFileSync } from 'node:child_process';
import { resolve, join } from 'node:path';

const root = process.env.LOOM_TEST_ROOT;
if (!root || !existsSync(join(root, '.test-only'))) throw Error('Run go run ./e2e --web');
const repo = resolve(import.meta.dirname, '../..');
for (const file of ['go.mod', 'go.sum', 'assets_embed.go']) cpSync(join(repo, file), join(root, file));
symlinkSync(join(repo, 'backend'), join(root, 'backend'), 'dir');
for (const [project, sources] of [
  ['api', ['package.json', 'tsconfig.json', 'core.json', 'ai.json', 'client.mjs', 'public.mjs', 'swift.mjs', 'docs.mjs', 'check-private.mjs']],
  ['frontend', ['package.json', 'tsconfig.json', 'index.html', 'src', 'vite.config.ts']],
]) {
  const source = join(repo, project);
  const cwd = join(root, project);
  mkdirSync(cwd, { recursive: true });
  for (const path of sources) cpSync(join(source, path), join(cwd, path), { recursive: true });
  if (!existsSync(join(source, 'node_modules'))) throw Error('Run npm ci --prefix ' + project);
  symlinkSync(join(source, 'node_modules'), join(cwd, 'node_modules'), 'dir');
  const run = (target) => {
    try {
      execFileSync('npm', ['run', target], { cwd, stdio: 'pipe' });
    } catch (error) {
      process.stderr.write(error.stdout ?? '');
      process.stderr.write(error.stderr ?? '');
      throw new Error(project + ' ' + target + ' failed');
    }
  };
  if (project === 'api') {
    run('check:private');
    run('build');
  } else {
    run('bundle');
  }
}
