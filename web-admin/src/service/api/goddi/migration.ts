import { post } from './client';

export type ImportKind = 'addresses' | 'reservations' | 'records' | 'assets';
export type ImportAction = 'history' | 'columns' | 'review' | 'commit';

export interface BatchReceipt {
  id: string;
  committed_at: number;
  created: number;
  unchanged: number;
  steps: { line: number; resource: string; parent: string; undo: string }[];
}

export interface ImportReview {
  fields?: string[];
  columns?: string[];
  digest?: string;
  created: number;
  unchanged: number;
  conflicts: number;
  rows?: { line: number; label: string; target: string; action: 'create'|'conflict'|'unchanged'; field?: string; issue?: string }[];
  receipt?: BatchReceipt;
  history?: BatchReceipt[];
  errors_csv?: string;
  applied: boolean;
  replayed: boolean;
}

export function migrate(kind: ImportKind, action: ImportAction, input: {
  csv?: string; mapping?: Record<string,string>; defaults?:Record<string,string>; digest?:string
} = {}) {
  const body={action,...input};
  switch(kind){
    case 'assets':return post<ImportReview>('/ddi/imports/assets',body);
    case 'addresses':return post<ImportReview>('/ddi/imports/addresses',body);
    case 'reservations':return post<ImportReview>('/ddi/imports/reservations',body);
    case 'records':return post<ImportReview>('/ddi/imports/records',body);
  }
}
