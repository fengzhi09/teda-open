import type { WebProjectInfo, WebProjectLocation } from '../api/types';
import { exampleId, revision, type ExampleId } from './trashApi';

const PROJECT_ID = /^[A-Za-z0-9_-]+$/;

export function readProjectInfo(value: unknown): WebProjectInfo {
  const item = value as Partial<WebProjectInfo> | null;
  if (!item || typeof item.id !== 'string' || !PROJECT_ID.test(item.id) ||
      typeof item.label !== 'string' || !item.label.trim() ||
      typeof item.instance_id !== 'string' || !item.instance_id ||
      typeof item.workspace_id !== 'string' || !item.workspace_id ||
      (item.revision !== undefined && !revision.safeParse(item.revision).success) ||
      (item.goal_id !== undefined && (typeof item.goal_id !== 'string' || !item.goal_id)) ||
      (item.folder !== undefined && (typeof item.folder !== 'string' || !item.folder ||
        item.folder === '.' || item.folder === '..' || /[/\\]/.test(item.folder)))) {
    throw new Error('项目列表的标识无效。');
  }
  return item as WebProjectInfo;
}

export interface ProjectDirectory {
  projects: WebProjectInfo[];
  creator?: WebProjectInfo;
  trashController?: WebProjectInfo;
  creatorLocation?: WebProjectLocation;
  hasRealProjects: boolean;
  removedExampleIds?: ExampleId[];
}

export function readLocation(value: unknown): WebProjectLocation | undefined {
  if (value === undefined) return;
  const item = value as { state?: unknown; label?: unknown; reason?: unknown; ref?: unknown } | null;
  if (item && typeof item.label === 'string' && item.label.trim()) {
    if (item.state === 'saved') return { state: 'saved', label: item.label };
    if (item.state === 'suggested' && typeof item.reason === 'string' && item.reason.trim() &&
        typeof item.ref === 'string' && item.ref.trim()) {
      return { state: 'suggested', label: item.label, reason: item.reason, ref: item.ref };
    }
  }
  throw new Error('项目文件夹建议无效。');
}

export function readDirectory(value: unknown): ProjectDirectory {
  const collection = value as { projects?: unknown; creator?: unknown; trash_controller?: unknown;
    has_real_projects?: unknown; removed_example_ids?: unknown } | null;
  if (!Array.isArray(collection?.projects)) throw new Error('项目列表格式无效。');
  const projects = collection.projects.map(readProjectInfo);
  const creator = collection.creator === undefined ? undefined : readProjectInfo(collection.creator);
  const trashController = collection.trash_controller === undefined ? undefined : readProjectInfo(collection.trash_controller);
  const ids = new Set(projects.map(project => project.id));
  if (ids.size !== projects.length || (creator && ids.has(creator.id)) ||
      (trashController && (creator || ids.has(trashController.id)))) {
    throw new Error('项目列表的标识重复。');
  }
  const creatorLocation = readLocation((collection.creator as { location?: unknown } | undefined)?.location);
  const removedExampleIds = collection.removed_example_ids === undefined ? undefined
    : exampleId.array().parse(collection.removed_example_ids);
  if (collection.has_real_projects !== undefined && typeof collection.has_real_projects !== 'boolean') {
    throw new Error('项目列表的示例状态无效。');
  }
  return {
    projects, creator, trashController, creatorLocation, removedExampleIds,
    hasRealProjects: Boolean(projects.length || collection.has_real_projects),
  };
}
