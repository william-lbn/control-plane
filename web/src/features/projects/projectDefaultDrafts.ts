import type { PostgresRuntime } from '../../api';
import type { DefaultSelection, ProjectComputeDefaults } from '../../api/projectDefaults';
import {
  matchesDefaultRuntime,
  resolveProjectDefault,
  sameSelection,
} from '../../api/projectDefaults.ts';
import { defaultBirthBounds, editingEqualRange, validBirthSizing } from '../compute/sizing.ts';
import type { SizingEditorState } from '../compute/SizingFields';

type PresetDraft = DefaultSelection & {
  editor?: SizingEditorState;
  review?: boolean;
};

// One in-memory set per account, project and catalog snapshot. The empty
// flavor ID is valid only for a verified, unnamed release.
export type DefaultSession = {
  actor: string;
  current: ProjectComputeDefaults;
  options: PostgresRuntime[];
  draft?: PresetDraft;
  other: ReadonlyMap<string, PresetDraft>;
};

export function openDefaults(
  actor: string,
  current: ProjectComputeDefaults,
  options: PostgresRuntime[],
  previous?: DefaultSession,
): DefaultSession {
  const saved = resolveProjectDefault(current, options);
  const fresh: DefaultSession = {
    actor,
    current,
    options,
    draft: saved ? { flavor_id: current.flavor_id, autoscaling: current.autoscaling } : undefined,
    other: new Map(),
  };
  if (!previous) return fresh;
  const before = previous.current;
  if (
    !actor ||
    previous.actor !== actor ||
    before.project_id !== current.project_id ||
    before.postgres_version !== current.postgres_version ||
    before.region_id !== current.region_id
  )
    return fresh;
  if (current.revision < before.revision) throw new Error('项目修订号已过期。');
  if (before.revision === current.revision && before.catalog_version === current.catalog_version)
    return { ...fresh, draft: previous.draft ?? fresh.draft, other: previous.other };

  // The user explicitly asked to keep the visible draft across a reread.
  // A changed revision cannot silently adopt old inputs or hidden mode history.
  const prior = previous.draft;
  if (!prior || (sameSelection(before, prior) && !editingEqualRange(prior.autoscaling)))
    return fresh;
  return {
    ...fresh,
    draft: { flavor_id: prior.flavor_id, autoscaling: prior.autoscaling, review: true },
  };
}

export function selectDefaultPreset(
  session: DefaultSession,
  item: PostgresRuntime,
  carry = false,
): DefaultSession {
  const { draft, current, options } = session;
  const id = item.flavor_id;
  if (
    id === undefined ||
    !options.includes(item) ||
    !matchesDefaultRuntime(current, item) ||
    draft?.flavor_id === id
  )
    return session;
  const other = new Map(session.other);
  if (draft) other.set(draft.flavor_id, draft);
  let next = other.get(id);
  other.delete(id);
  if (carry) {
    if (!draft || !validBirthSizing(draft.autoscaling, item)) return session;
    next = { flavor_id: id, autoscaling: draft.autoscaling, review: draft.review };
  }
  return {
    ...session,
    other,
    draft: next ?? {
      flavor_id: id,
      autoscaling: current.flavor_id === id ? current.autoscaling : defaultBirthBounds(item),
    },
  };
}

export function canSaveDefault(session: DefaultSession) {
  const { current, options, draft } = session;
  if (!draft || draft.review) return false;
  const item = options.find((row) => row.flavor_id === draft.flavor_id);
  return (
    !!item &&
    matchesDefaultRuntime(current, item) &&
    validBirthSizing(draft.autoscaling, item) &&
    (current.stale || current.inherited || !sameSelection(current, draft))
  );
}
