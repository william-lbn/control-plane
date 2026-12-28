// Full builds consume entire source directories as well as the image locks.
// Generate the list from the reviewed Git tree, never from an earlier checksum file.
import { createHash } from 'node:crypto';

const files = [
  '.dockerignore', '.github/workflows/functions-vm.yml',
  'containers/builders.lock.json', 'containers/functions.lock.json',
  'Dockerfile.functions-rootfs', 'Dockerfile.functions-vm',
  'tools/build-functions-vm.sh', 'tools/functions-build-inputs.mjs', 'tools/functions-build-receipt.mjs',
  'api/go.mod', 'api/go.sum', 'api/cmd/function-supervisor/main.go',
  'services/functions/package.json', 'services/functions/package-lock.json',
  'services/functions/guest/image-spec.yaml', 'services/functions/guest/inittab',
];
const directories = [
  'api/cmd/function-supervisor', 'api/internal/functions',
  'services/functions/runtime', 'services/functions/guest',
];
// Return a copy so command-line pathspec changes cannot mutate validation.
export const sourcePaths = () => [...files, ...directories];

const hash = (algorithm, data) => createHash(algorithm).update(data).digest('hex');

export function sourceLocks(tree, read) {
  const rows = tree.split('\0');
  if (rows.pop() !== '') throw new Error('Incomplete Functions tree');
  const entries = new Map();
  for (const row of rows) {
    const match = /^(100644|100755) blob ([a-f0-9]{40})\t([a-zA-Z0-9_./-]+)$/.exec(row);
    if (!match) throw new Error('Expected a regular Functions source file');
    const [, mode, id, path] = match;
    if (entries.has(path) || path.split('/').some((part) => ['', '.', '..'].includes(part)) ||
        !(files.includes(path) || directories.some((dir) => path.startsWith(dir + '/')))) {
      throw new Error('Unexpected Functions source path');
    }
    const contents = read(path, mode);
    const bytes = Buffer.concat([Buffer.from('blob ' + contents.length + '\0'), contents]);
    if (hash('sha1', bytes) !== id) throw new Error('Functions source differs from commit: ' + path);
    entries.set(path, hash('sha256', contents));
  }
  const paths = [...entries.keys()].sort();
  if (!files.every((file) => entries.has(file)) ||
      !directories.every((dir) => paths.some((path) => path.startsWith(dir + '/')))) {
    throw new Error('Missing Functions source');
  }
  return paths.map((path) => entries.get(path) + '  ' + path + '\n').join('');
}

export function confirmLocks(actual, expected) {
  if (!expected.length || !actual.equals(Buffer.from(expected))) {
    throw new Error('Functions input receipt differs from the complete reviewed tree');
  }
}
