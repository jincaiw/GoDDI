import { get } from './client';

export interface PrefixPlan {
  spaces: { id: string; name: string }[];
  space_id: string;
  prefixes: { id: string; name: string; cidr: string; depth: number; container: boolean; parent_id?: string }[];
  selected: string;
  child_bits: number;
  total?: string;
  available?: string;
  candidates: string[];
  blocked?: 'spaces' | 'host';
  basis: 'ipam' | 'configured' | 'observed';
}

export interface Bindings {
  source: 'disabled' | 'unavailable' | 'stopped' | 'lab';
  addresses: number;
  prefixes: number;
  total: number;
  items: {
    id: string;
    scope_id: string;
    pool_id: string;
    resource: string;
    duid: string;
    iaid: number;
    kind: 'na' | 'pd';
    status: string;
    generation: number;
    since: string;
    valid_end: string;
    changed?: string;
  }[];
}

export function prefixPlan(space_id?: string, parent_id?: string, bits?: number) {
  return get<PrefixPlan>('/ipam/ipv6/prefixes', { space_id, parent_id, bits });
}

export function bindingHistory(filters: { resource: string; duid: string; iaid: string }, page: number) {
  return get<Bindings>('/dhcp/v6/bindings', { ...filters, page });
}
