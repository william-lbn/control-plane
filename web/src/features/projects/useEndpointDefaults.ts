import { useEffect, useState } from 'react';
import { api } from '../../api';
import type { Capabilities, PostgresRuntime } from '../../api';
import {
  getProjectComputeDefaults,
  resolveProjectDefault,
  selectableDefaults,
} from '../../api/projectDefaults';
import type { ProjectComputeDefaults } from '../../api/projectDefaults';
import { matchesEndpointProject, usesProjectDefaults } from './endpointDefaults';
import type { EndpointProject } from './endpointDefaults';

type Preview = {
  value: ProjectComputeDefaults;
  choices: PostgresRuntime[];
  runtime?: PostgresRuntime;
};

export function useEndpointDefaults(project: EndpointProject | undefined, projectId?: string) {
  const [preview, setPreview] = useState<Preview>();
  const [pending, setPending] = useState(false);
  const [error, setError] = useState('');
  const [revision, setRevision] = useState(0);
  const enabled = usesProjectDefaults(project);
  const current =
    project && project.id === projectId && preview && matchesEndpointProject(project, preview.value)
      ? preview
      : undefined;
  const version = project?.postgres_version;
  const region = project?.region_id;
  const id = project?.id;
  const source = project?.source;
  const state = project?.state;
  const mode = project?.branch_compute_mode;

  useEffect(() => {
    if (!enabled || !projectId || projectId !== id || !version || !region || !source || !state)
      return;
    const controller = new AbortController();
    const { signal } = controller;
    setPending(true);
    setError('');
    void Promise.all([
      getProjectComputeDefaults(projectId, signal),
      api<Capabilities>('/api/v1/capabilities', { signal, cache: 'no-store' }),
    ])
      .then(([value, capabilities]) => {
        if (signal.aborted) return;
        if (
          !matchesEndpointProject(
            {
              id,
              source,
              state,
              branch_compute_mode: mode,
              postgres_version: version,
              region_id: region,
            },
            value,
          )
        )
          throw new Error('项目、版本或地域已变化，请重新打开创建窗口。');
        const choices = selectableDefaults(value, capabilities.compute_flavors ?? []);
        if (!choices.length) throw new Error('当前没有与项目目录版本一致的可用规格，请重新读取。');
        const runtime = resolveProjectDefault(value, choices);
        if (!runtime && !value.stale) throw new Error('默认值与规格目录不匹配，请重新读取。');
        setPreview({ value, choices, runtime });
      })
      .catch((reason) => {
        if (!signal.aborted) setError(reason instanceof Error ? reason.message : String(reason));
      })
      .finally(() => {
        if (!signal.aborted) setPending(false);
      });
    return () => controller.abort();
  }, [enabled, projectId, id, version, region, source, state, mode, revision]);

  return {
    enabled,
    pending,
    error,
    preview: current,
    ready: !!current && !pending && !error,
    invalidate: () => setError('创建未获受理。已保留输入，请重新读取项目默认值和规格后再确认。'),
    reload: () => {
      setPending(true);
      setRevision((n) => n + 1);
    },
  };
}
