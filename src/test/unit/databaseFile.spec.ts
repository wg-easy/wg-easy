import { mkdtemp, readFile, rm, stat, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';

import { afterEach, beforeEach, describe, expect, test } from 'vitest';

import { restrictDatabaseFile } from '#db/file';

describe('restrictDatabaseFile', () => {
  let dir: string;

  beforeEach(async () => {
    dir = await mkdtemp(join(tmpdir(), 'wg-easy-db-'));
  });

  afterEach(async () => {
    await rm(dir, { recursive: true, force: true });
  });

  const modeOf = async (path: string) => (await stat(path)).mode & 0o777;

  test('creates a missing database file readable only by its owner', async () => {
    const path = join(dir, 'wg-easy.db');

    await restrictDatabaseFile(path);

    expect(await modeOf(path)).toBe(0o600);
  });

  test('tightens an existing database file and keeps its contents', async () => {
    const path = join(dir, 'wg-easy.db');
    await writeFile(path, 'existing data', { mode: 0o644 });

    await restrictDatabaseFile(path);

    expect(await modeOf(path)).toBe(0o600);
    expect(await readFile(path, 'utf8')).toBe('existing data');
  });

  test('tightens sidecar files left by an earlier run', async () => {
    const path = join(dir, 'wg-easy.db');
    await writeFile(path, '', { mode: 0o644 });
    await writeFile(path + '-journal', '', { mode: 0o644 });
    await writeFile(path + '-wal', '', { mode: 0o644 });

    await restrictDatabaseFile(path);

    expect(await modeOf(path + '-journal')).toBe(0o600);
    expect(await modeOf(path + '-wal')).toBe(0o600);
  });

  test('tightens a nonempty WAL and keeps its contents', async () => {
    const path = join(dir, 'wg-easy.db');
    await writeFile(path, '', { mode: 0o600 });
    await writeFile(path + '-wal', 'uncheckpointed pages', { mode: 0o644 });

    await restrictDatabaseFile(path);

    expect(await modeOf(path + '-wal')).toBe(0o600);
    expect(await readFile(path + '-wal', 'utf8')).toBe('uncheckpointed pages');
  });

  test('leaves files that are already private alone', async () => {
    const path = join(dir, 'wg-easy.db');
    await writeFile(path, '', { mode: 0o700 });
    await writeFile(path + '-wal', '', { mode: 0o400 });

    await restrictDatabaseFile(path);

    expect(await modeOf(path)).toBe(0o700);
    expect(await modeOf(path + '-wal')).toBe(0o400);
  });
});
