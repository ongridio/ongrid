import { create } from 'zustand';
import { persist, createJSONStorage } from 'zustand/middleware';

export type Session = {
  access_token: string;
  refresh_token?: string;
  role: string;
  email: string;
};

export type AuthState = {
  loginKey: string | null;
  token: string | null;
  refreshToken: string | null;
  email: string | null;
  role: string | null;
  setSession(s: Session, renewed?: boolean): void;
  logout(): void;
};

export const useAuth = create<AuthState>()(
  persist(
    (set) => ({
      loginKey: null,
      token: null,
      refreshToken: null,
      email: null,
      role: null,
      setSession: (s, renewed = false) =>
        set(state => ({
          // Client-side identity for one login across tabs, never a credential.
          loginKey: renewed ? state.loginKey : Array.from(crypto.getRandomValues(new Uint32Array(4))).join('-'),
          token: s.access_token,
          refreshToken: s.refresh_token ?? null,
          role: s.role,
          email: s.email,
        })),
      logout: () => set({ loginKey: null, token: null, refreshToken: null, email: null, role: null }),
    }),
    {
      name: 'ongrid.auth',
      storage: createJSONStorage(() => localStorage),
    }
  )
);

export function getToken(): string | null {
  return useAuth.getState().token;
}

export function getRefreshToken(): string | null {
  return useAuth.getState().refreshToken;
}

if (typeof window !== 'undefined') {
  window.addEventListener('storage', event => {
    if (event.key !== 'ongrid.auth') return;
    const previous = useAuth.getState().loginKey;
    void useAuth.persist.rehydrate();
    const next = useAuth.getState().loginKey;
    if (previous && next && previous !== next) window.location.reload();
  });
}
