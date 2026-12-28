// The full build and publication must agree on the exact base images. A port
// belongs to the registry authority, never to a repository component or tag.
import { execFileSync } from 'node:child_process';
import { confirmLocks, sourceLocks, sourcePaths } from './functions-build-receipt.mjs';
import { createHash } from 'node:crypto';
import { lstatSync, readFileSync, realpathSync } from 'node:fs';
import { join } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

export function pinnedImage(ref) {
  const invalid = () => { throw new Error('Expected a repository pinned by sha256'); };
  if (typeof ref !== 'string') invalid();
  const [name, hash, ...tail] = ref.split('@');
  if (!name || name.length > 255 || tail.length || !/^sha256:[a-f0-9]{64}$/.test(hash)) invalid();
  const parts = name.split('/');
  const first = parts[0];
  if (parts.length > 1 && (/[.:]/.test(first) || first === 'localhost')) {
    const [host, port, ...extra] = parts.shift().split(':');
    if (extra.length || host.split('.').some(
      (label) => !/^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/.test(label)
    )) invalid();
    if (port !== undefined && (!/^[1-9]\d{0,4}$/.test(port) || Number(port) > 65535)) invalid();
  }
  if (parts.some((part) => !/^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*$/.test(part))) invalid();
  return ref;
}

export function fullInputs(lock, builders) {
  const stamp = lock.debian_snapshot;
  if (typeof stamp !== 'string' || !/^\d{8}T\d{6}Z$/.test(stamp) ||
      lock.architecture !== 'linux/amd64' || lock.root_disk_size !== '2G' ||
      lock.contract !== 'isolated-neonvm-functions-v1' ||
      typeof lock.autoscaling_commit !== 'string' || !/^[a-f0-9]{40}$/.test(lock.autoscaling_commit)) {
    throw new Error('Invalid Functions VM lock');
  }
  return {
    go: pinnedImage(builders.images.go),
    node: pinnedImage(lock.node_image),
    builder: pinnedImage(lock.vm_builder),
    daemon: pinnedImage(lock.vm_daemon),
    // Required for deployment provenance, not a build-time container.
    kernel: pinnedImage(lock.vm_kernel),
    snapshot: stamp,
  };
}

// Supplying a layout is an explicit offline choice. Do not silently retry a
// registry. BuildKit consumes the selected root by digest and verifies layers.
export function checkLayout(directory, ref) {
  const hash = pinnedImage(ref).split('@sha256:')[1];
  if (typeof directory !== 'string' || !/^\/[a-zA-Z0-9/_.-]+$/.test(directory) ||
      directory.split('/').some((part) => part === '..' || part === '.')) {
    throw new Error('Invalid OCI input directory');
  }
  const regular = (name) => {
    const file = join(directory, name);
    const stat = lstatSync(file);
    if (realpathSync(file) !== join(realpathSync(directory), name) || !stat.isFile() ||
        !stat.size || stat.size > 16 * 1024 * 1024) throw new Error('Invalid OCI metadata file');
    return readFileSync(file);
  };
  const layout = JSON.parse(regular('oci-layout'));
  const index = JSON.parse(regular('index.json'));
  if (layout.imageLayoutVersion !== '1.0.0' || index.schemaVersion !== 2 ||
      !Array.isArray(index.manifests) || !index.manifests.length) {
    throw new Error('Invalid OCI layout metadata');
  }
  // Multi-platform roots may be nested under the layout index.
  const bytes = regular('blobs/sha256/' + hash);
  if (createHash('sha256').update(bytes).digest('hex') !== hash) throw new Error('OCI digest mismatch');
  const root = JSON.parse(bytes);
  const manifest = root.config?.digest && Array.isArray(root.layers);
  const list = Array.isArray(root.manifests) && root.manifests.length > 0;
  if (root.schemaVersion !== 2 || Boolean(manifest) === list) {
    throw new Error('Expected an OCI index or manifest');
  }
}

function reviewedLocks() {
  const root = realpathSync(fileURLToPath(new URL('..', import.meta.url)));
  const revision = process.env.FUNCTIONS_SOURCE_COMMIT;
  const git = (...args) => execFileSync('git', ['--no-replace-objects', ...args], {
    cwd: root, encoding: 'utf8', maxBuffer: 8 * 1024 * 1024,
  });
  if (!/^[a-f0-9]{40}$/.test(revision) || git('rev-parse', 'HEAD') !== revision + '\n') {
    throw new Error('Expected the reviewed Functions commit');
  }
  const scope = sourcePaths();
  // Indexed additions disappear from ls-files --others and are absent from HEAD.
  git('diff', '--cached', '--quiet', revision, '--', ...scope);
  // Include ignored files here. Docker COPY and the guest directory mount may see them.
  if (git('ls-files', '--others', '-z', '--', ...scope)) throw new Error('Untracked Functions input');
  const tree = git('ls-tree', '-rz', '--full-tree', revision, '--', ...scope);
  return sourceLocks(tree, (path, mode) => {
    const name = join(root, path);
    const info = lstatSync(name);
    if (realpathSync(name) !== name || !info.isFile() || Boolean(info.mode & 0o100) !== (mode === '100755')) {
      throw new Error('Invalid Functions file or mode: ' + path);
    }
    return readFileSync(name);
  });
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const [mode, ...args] = process.argv.slice(2);
  const readLock = (name) => JSON.parse(readFileSync(new URL('../containers/' + name, import.meta.url)));
  if (mode === 'locks' && !args.length) {
    process.stdout.write(reviewedLocks());
  } else if (mode === 'verify-locks' && !args.length) {
    confirmLocks(readFileSync(new URL('../artifacts/functions-vm/input-locks.sha256', import.meta.url)), reviewedLocks());
  } else if (mode === 'derived' && args.length === 3) {
    const go = args[2] || readLock('builders.lock.json').images.go;
    const refs = [args[0], args[1], go].map(pinnedImage);
    for (const [i, key] of ['PARENT', 'RUNNER', 'GO_BUILDER'].entries()) {
      const path = process.env['FUNCTIONS_' + key + '_OCI_LAYOUT'];
      if (path !== undefined) checkLayout(path, refs[i]);
    }
    console.log(go);
  } else if ((mode === 'full' || mode === 'publication') && !args.length) {
    const inputs = fullInputs(readLock('functions.lock.json'), readLock('builders.lock.json'));
    if (mode === 'full') {
      console.log([inputs.go, inputs.node, inputs.builder, inputs.daemon, inputs.snapshot].join('\n'));
    } else {
      confirmLocks(readFileSync(new URL('../artifacts/functions-vm/input-locks.sha256', import.meta.url)), reviewedLocks());
      console.log('GO_BUILDER_IMAGE=' + inputs.go);
      console.log('FUNCTIONS_NODE_BUILDER_IMAGE=' + inputs.node);
      console.log('DEBIAN_SNAPSHOT=' + inputs.snapshot);
    }
  } else {
    throw new Error('Unknown Functions input mode or arguments');
  }
}
