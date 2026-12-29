import { type TedaWebClient, WebAPIError } from '../api/client';
import type {
  PresalesCurrentArgs,
  PresalesCurrentOut,
  PresalesPreflightArgs,
  PresalesPreflightOut,
  PresalesPublishArgs,
  PresalesPublishOut,
  PresalesRevokeArgs,
  PresalesRevokeOut,
  PresalesSelectArgs,
  PresalesSelectOut,
  PresalesStatusArgs,
  PresalesStatusOut,
} from '../api/types';
import {
  normalizeRelativeSubDir,
  validateRelativeSubDir,
  validateStoreId,
  validateTeamToken,
} from './presalesUtils';

/**
 * B16 T61 单店客服资料受限网页通道 RPC 封装。
 * 严格复用持有网页会话的 TedaWebClient（同源 POST /web/api + HttpOnly Cookie + X-TEDA-CSRF + Teda-UI-Revision: 2），
 * 绝不读取原生令牌，绝不向服务端提交客户端绝对路径或未确认写操作。
 */

export function fetchPresalesStatus(
  client: TedaWebClient,
  args: PresalesStatusArgs = {},
  signal?: AbortSignal,
): Promise<PresalesStatusOut> {
  return client.getPresalesStatus(args, signal);
}

export function fetchPresalesCurrent(
  client: TedaWebClient,
  args: PresalesCurrentArgs = {},
  signal?: AbortSignal,
): Promise<PresalesCurrentOut> {
  const store = args.store?.trim() ?? '';
  const team = args.team?.trim() ?? '';
  if ((store === '') !== (team === '')) {
    return Promise.reject(
      new WebAPIError(
        400,
        'InvalidArgument',
        '查询指定单店生效版本时必须同时提供店铺标识与团队标识，或两者留空查询当前活动店铺。',
        false,
      ),
    );
  }
  if (store) {
    const storeErr = validateStoreId(store);
    if (storeErr) {
      return Promise.reject(new WebAPIError(400, 'InvalidArgument', storeErr, false));
    }
  }
  return client.getPresalesCurrent(
    {
      expected_backend_instance_id: args.expected_backend_instance_id,
      ...(store ? { store, team } : {}),
    },
    signal,
  );
}

export function runPresalesPreflight(
  client: TedaWebClient,
  args: PresalesPreflightArgs,
  signal?: AbortSignal,
): Promise<PresalesPreflightOut> {
  const rootRef = args.root_ref.trim();
  if (!rootRef) {
    return Promise.reject(
      new WebAPIError(400, 'InvalidArgument', '必须先选择一个受控资料根目录。', false),
    );
  }
  const subDirErr = validateRelativeSubDir(args.sub_dir);
  if (subDirErr) {
    return Promise.reject(new WebAPIError(400, 'AccessDenied', subDirErr, false));
  }
  if (args.inspect_candidate) return client.preflightPresales(args, signal);
  const storeErr = validateStoreId(args.store);
  if (storeErr) {
    return Promise.reject(new WebAPIError(400, 'InvalidArgument', storeErr, false));
  }
  const teamErr = validateTeamToken(args.team);
  if (teamErr) {
    return Promise.reject(new WebAPIError(400, 'InvalidArgument', teamErr, false));
  }
  if (!args.brands.length) {
    return Promise.reject(
      new WebAPIError(400, 'InvalidArgument', '请至少填写一个授权品牌。', false),
    );
  }
  return client.preflightPresales(
    {
      ...args,
      root_ref: rootRef,
      sub_dir: normalizeRelativeSubDir(args.sub_dir),
      store: args.store.trim(),
      team: args.team.trim(),
    },
    signal,
  );
}

export function commitPresalesPublish(
  client: TedaWebClient,
  args: PresalesPublishArgs,
  signal?: AbortSignal,
): Promise<PresalesPublishOut> {
  if (!args.confirmed) {
    return Promise.reject(
      new WebAPIError(
        400,
        'ConsentRequired',
        '尚未取得用户明确确认，未提交单店资料发布。',
        false,
      ),
    );
  }
  const subDirErr = validateRelativeSubDir(args.sub_dir);
  if (subDirErr) {
    return Promise.reject(new WebAPIError(400, 'AccessDenied', subDirErr, false));
  }
  return client.publishPresales(
    {
      ...args,
      sub_dir: normalizeRelativeSubDir(args.sub_dir),
    },
    signal,
  );
}

export function commitPresalesSelect(
  client: TedaWebClient,
  args: PresalesSelectArgs,
  signal?: AbortSignal,
): Promise<PresalesSelectOut> {
  if (!args.confirmed) {
    return Promise.reject(
      new WebAPIError(
        400,
        'ConsentRequired',
        '尚未取得用户明确确认，未切换单店资料。',
        false,
      ),
    );
  }
  if (args.mode === 'demo' && !args.allow_synthetic_demo) {
    return Promise.reject(
      new WebAPIError(
        400,
        'ConsentRequired',
        '启用合成演示模式必须勾选双重明确确认，避免将示例数据当作真实库存。',
        false,
      ),
    );
  }
  return client.selectPresales(args, signal);
}

export function commitPresalesRevoke(
  client: TedaWebClient,
  args: PresalesRevokeArgs,
  signal?: AbortSignal,
): Promise<PresalesRevokeOut> {
  if (!args.confirmed) {
    return Promise.reject(
      new WebAPIError(
        400,
        'ConsentRequired',
        '尚未取得用户明确确认，未执行单店资料撤权。',
        false,
      ),
    );
  }
  return client.revokePresales(args, signal);
}
