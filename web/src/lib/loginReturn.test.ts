import { describe, expect, it } from 'vitest';
import { loginDestination, safeLoginReturn } from './loginReturn';

describe('login return', () => {
  it('preserves a local approval destination', () => expect(safeLoginReturn('/approvals/a-123')).toBe('/approvals/a-123'));
  it.each(['//evil.example', '/\\evil.example', 'https://evil.example', '/login', '/\n/evil.example',
    '/a/..//evil.example', '/LOGIN/', '/login/oidc?code=old', '/%6cogin', '/%ZZ', null, {}])(
    'rejects unsafe destination %j', value => {
      expect(safeLoginReturn(value)).toBe('/');
      expect(loginDestination(value, 'admin')).toBe('/');
    },
  );

  it.each(['/settings', '/Settings/health?tab=status', '/admin/', '/admin/sso#providers', '/audit', '/a/../%61dmin/users'])(
    'restores %s only when the new account is an admin', from => {
      expect(loginDestination(from, 'viewer')).toBe('/');
      expect(loginDestination(from, 'user')).toBe('/');
      expect(loginDestination(from, null)).toBe('/');
      expect(loginDestination(from, 'admin')).toBe(safeLoginReturn(from));
    },
  );

  it.each(['/devices?roles=network#current', '/alerts/incidents/12', '/approvals/a-123', '/settings/webshell', '/admin/webshell'])(
    'preserves the accessible deep link %s', from => expect(loginDestination(from, 'viewer')).toBe(from),
  );

  it('defaults to home without a destination', () => expect(loginDestination(undefined, 'viewer')).toBe('/'));
});
