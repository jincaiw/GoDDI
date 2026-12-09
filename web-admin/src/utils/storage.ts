import { createLocalforage, createStorage } from '@sa/utils';

const storagePrefix = import.meta.env.VITE_STORAGE_PREFIX || '';

// R11-003: UI preferences are scoped by the service identity in
// VITE_STORAGE_PREFIX and by the signed-in account. Without the account part,
// two operators sharing a browser inherit each other's language/theme choices.
// The auth token lives in plain sessionStorage (the login page has no account
// scope yet), so it is the source of the account identity here.
function accountScope(): string {
  try {
    const token = window.sessionStorage.getItem('token') || '';
    if (!token) return 'anonymous';
    const payload = token.split('.')[1];
    if (!payload) return 'anonymous';
    const base64 = payload.replace(/-/g, '+').replace(/_/g, '/');
    const padded = base64 + '='.repeat((4 - (base64.length % 4)) % 4);
    const claims = JSON.parse(atob(padded)) as { uname?: string };
    const name = String(claims.uname || '').replace(/[^A-Za-z0-9_.-]/g, '_');
    return name || 'anonymous';
  } catch {
    return 'anonymous';
  }
}

function scopedPrefix(): string {
  return `${storagePrefix}${accountScope()}__`;
}

export const localStg = createStorage<StorageType.Local>('local', scopedPrefix);

export const sessionStg = createStorage<StorageType.Session>('session', scopedPrefix);

export const localforage = createLocalforage<StorageType.Local>('local');
