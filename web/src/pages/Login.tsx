import { Button } from '@/components/ui/Button';
import { Label, Input } from '@/components/ui';
import { useEffect, useState, type FormEvent } from 'react';
import { useNavigate, useLocation } from 'react-router-dom';
import { loginDestination } from '@/lib/loginReturn';
import { KeyRound, Loader2 } from 'lucide-react';
import { loginOptions, ssoMessage, startSSO, type Identity } from '@/api/sso';
import { login } from '@/api/auth';
import { useAuth } from '@/store/auth';
import { ApiError } from '@/api/client';
import { OngridLogo } from '@/components/OngridLogo';
import { useI18n } from '@/i18n/locale';

export default function LoginPage() {
  const navigate = useNavigate();
  const location = useLocation();
  const setSession = useAuth((s) => s.setSession);
  const { tr } = useI18n();
  const [email, setEmail] = useState('');
  const [password, setPassword] = useState('');
  const [pending, setPending] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [providers, setProviders] = useState<Identity[]>([]);
  const [starting, setStarting] = useState<number | null>(null);

  useEffect(() => {
    void loginOptions().then(res => setProviders(res.items)).catch(() => setProviders([]));
    const reset = () => setStarting(null);
    window.addEventListener('pageshow', reset);
    return () => window.removeEventListener('pageshow', reset);
  }, []);

  async function signIn(id: number) {
    setStarting(id);
    setError(null);
    try {
      await startSSO(id, location.state?.from);
    } catch (err) {
      setError(ssoMessage(err));
      setStarting(null);
    }
  }

  async function onSubmit(e: FormEvent) {
    e.preventDefault();
    setError(null);
    setPending(true);
    try {
      const res = await login(email.trim(), password);
      const role = res.user?.role ?? res.role ?? 'user';
      setSession({
        access_token: res.access_token,
        refresh_token: res.refresh_token,
        role,
        email: res.user?.email ?? res.email ?? email.trim(),
      });
      navigate(loginDestination(location.state?.from, role), { replace: true });
    } catch (err) {
      if (err instanceof ApiError && err.code === 'oidc_required') {
        setError(tr('此账号仅允许单点登录，请使用管理员指定的入口。', 'Use the single sign-on provider required by your administrator.'));
      } else if (err instanceof ApiError && err.status === 401) {
        setError(tr('邮箱或密码错误', 'Invalid email or password'));
      } else if (err instanceof ApiError) {
        setError(err.message || tr('登录失败，请稍后重试', 'Sign-in failed; please try again'));
      } else {
        setError(tr('登录失败，请稍后重试', 'Sign-in failed; please try again'));
      }
    } finally {
      setPending(false);
    }
  }

  return (
    <div className="relative flex min-h-screen items-start justify-center bg-zinc-950 px-4 pt-[16vh]">
      {/* Brand backdrop — soft radial gradient only. The blown-up logo
          watermark in the corner was reported as visually noisy; the
          small logo inside the card is enough brand presence. */}
      <div
        aria-hidden
        className="pointer-events-none absolute inset-0 overflow-hidden"
        style={{
          background:
            'radial-gradient(circle at 30% 20%, rgba(140,109,240,0.12), transparent 55%), radial-gradient(circle at 70% 80%, rgba(48,166,208,0.10), transparent 55%)',
        }}
      />


      <div className="relative w-full max-w-sm rounded-2xl border border-zinc-800 bg-zinc-900/80 p-7 shadow-xl backdrop-blur">
        <div className="mb-6 text-center">
          <div className="mx-auto mb-4 flex h-20 w-20 items-center justify-center">
            <OngridLogo size={72} />
          </div>
          <h1 className="text-xl font-semibold text-zinc-100">{tr('登录到 Ongrid', 'Sign in to Ongrid')}</h1>
          <p className="mt-1 text-xs text-zinc-500">{tr('AIOps 工作台', 'AIOps Workbench')}</p>
        </div>

        <form onSubmit={onSubmit} className="space-y-3" noValidate>
          <div>
            <Label htmlFor="email" className="mb-1 block text-xs text-zinc-400">
              {tr('邮箱', 'Email')}
            </Label>
            <Input
              id="email"
              type="email"
              required
              autoComplete="email"
              autoFocus
              value={email}
              onChange={(e) => setEmail(e.target.value)}
              className="w-full"
              placeholder="you@example.com"
            />
          </div>

          <div>
            <Label htmlFor="password" className="mb-1 block text-xs text-zinc-400">
              {tr('密码', 'Password')}
            </Label>
            <Input
              id="password"
              type="password"
              required
              autoComplete="current-password"
              value={password}
              onChange={(e) => setPassword(e.target.value)}
              className="w-full"
              placeholder="••••••••"
            />
          </div>

          {error && (
            <div
              role="alert"
              className="rounded-lg border border-red-500/20 bg-red-500/10 px-3 py-2 text-xs text-red-300"
            >
              {error}
            </div>
          )}

          <Button variant="primary"
            type="submit"
            disabled={pending || starting !== null || !email || !password}
            aria-label={tr('登录', 'Sign in')}
            className="inline-flex w-full items-center justify-center gap-2 px-3 py-2 font-medium transition disabled:cursor-not-allowed"
          >
            {pending && <Loader2 size={14} className="animate-spin" />}
            <span>{tr('登录', 'Sign in')}</span>
          </Button>
        </form>
        {providers.length > 0 && (
          <div className="mt-5 space-y-2 pb-1">
            <div className="flex items-center gap-3 pb-2 text-xs text-zinc-400">
              <span className="h-px flex-1 bg-zinc-800" />
              {tr('单点登录', 'Single sign-on')}
              <span className="h-px flex-1 bg-zinc-800" />
            </div>
            {providers.map(provider => (
              <Button key={provider.id} variant="outline" className="w-full gap-2"
                disabled={pending || starting !== null} onClick={() => void signIn(provider.id)}>
                {starting === provider.id ? <Loader2 className="animate-spin" size={15} /> : <KeyRound size={15} />}
                <span className="truncate">{tr('使用 ' + provider.name + ' 登录', 'Continue with ' + provider.name)}</span>
              </Button>
            ))}
          </div>
        )}

      </div>
    </div>
  );
}
