import { useEffect, useRef, useState } from 'react';
import { Loader2, Search } from 'lucide-react';
import { searchShellCommands, type ShellCommand, type ShellSession } from '@/api/webshell';
import { Modal } from '@/components/Modal';
import { Button, Input } from '@/components/ui';
import { useI18n } from '@/i18n/locale';

type Props = {
  session?: ShellSession;
  onClose: () => void;
  userLabel: (id: number) => string;
};

export default function WebshellCommands({ session, onClose, userLabel }: Props) {
  const { locale, tr } = useI18n();
  const [input, setInput] = useState('');
  const [search, setSearch] = useState({ query: '', before: 0 });
  const [next, setNext] = useState<number>();
  const [rows, setRows] = useState<ShellCommand[]>([]);
  const [busy, setBusy] = useState(true);
  const [failed, setFailed] = useState(false);
  const list = useRef<HTMLDivElement>(null);

  useEffect(() => {
    const controller = new AbortController();
    setBusy(true);
    setFailed(false);
    if (!search.before) {
      setRows([]);
      setNext(undefined);
      list.current?.scrollTo?.(0, 0);
    }
    searchShellCommands(session?.id, search.query, search.before, controller.signal).then(page => {
      if (controller.signal.aborted) return;
      setRows(old => search.before ? [...old, ...page.items] : page.items);
      setNext(page.next_before);
    }).catch(() => {
      if (!controller.signal.aborted) setFailed(true);
    }).finally(() => {
      if (!controller.signal.aborted) setBusy(false);
    });
    return () => controller.abort();
  }, [search, session?.id]);

  return (
    <Modal open size="xl" resizable onClose={onClose} title={tr('WebSSH 命令审计', 'WebSSH command audit')}>
      <p className="mb-3 break-words text-xs text-text-muted">
        {session
          ? <span className="mr-2 text-text">{session.ssh_user} · {tr('设备', 'Device')} #{session.device_id} · {new Date(session.started_at).toLocaleString(locale)}</span>
          : tr('所有会话 · ', 'All sessions · ')}
        {tr('来自交互式 Bash，可能不包含子进程和脚本内部操作。', 'Interactive Bash events may omit subprocesses and script internals.')}
      </p>
      {session?.command_audit === 'partial' && <p role="status" className="mb-3 text-xs text-amber-600 dark:text-amber-400">
        {tr('本次会话的命令记录不完整。', 'Some command events were lost in this session.')}
      </p>}
      <form className="mb-3 flex items-center gap-2" onSubmit={event => {
        event.preventDefault();
        setSearch({ query: input.trim(), before: 0 });
      }}>
        <Input type="search" className="min-w-0 flex-1" maxLength={256} autoComplete="off"
          placeholder={tr('搜索命令或参数', 'Search commands or arguments')} aria-label={tr('搜索命令', 'Search commands')}
          value={input} onChange={event => setInput(event.target.value)} />
        <Button type="submit" variant="outline"><Search size={13} />{tr('搜索', 'Search')}</Button>
      </form>
      <div ref={list} className="max-h-[54vh] overflow-y-auto rounded-lg border border-border" aria-busy={busy}>
        {rows.map(row => (
          <div key={row.id} className="space-y-1.5 border-b border-border px-3 py-2.5 last:border-0">
            <div className="flex flex-wrap items-center gap-x-3 gap-y-1 break-all text-xs text-text-muted">
              <time dateTime={row.occurred_at}>{new Date(row.occurred_at).toLocaleString(locale)}</time>
              <span>{userLabel(row.ongrid_user_id)}</span>
              {row.occurrences && row.occurrences > 1 && (
                <span className="font-medium tabular-nums text-text">
                  {tr(`共 ${row.occurrences} 次`, `${row.occurrences} occurrences`)}
                </span>
              )}
              {!session && <span>{row.ssh_user} · {tr('设备', 'Device')} #{row.device_id}</span>}
            </div>
            <code className="block whitespace-pre-wrap break-all text-sm text-text" dir="ltr">{row.command}</code>
          </div>
        ))}
        {busy ? (
          <div role="status" className="flex justify-center gap-2 py-6 text-xs text-text-muted">
            <Loader2 size={14} className="animate-spin" />{tr('正在检索…', 'Searching…')}
          </div>
        ) : failed ? (
          <div role="alert" className="space-y-2 px-3 py-5 text-center text-sm">
            <p>{tr('无法读取命令记录', 'Could not load command history')}</p>
            <Button size="sm" onClick={() => setSearch({ ...search })}>{tr('重试', 'Retry')}</Button>
          </div>
        ) : (
          <>
            {rows.length === 0 && <p className="px-3 py-6 text-center text-sm text-text-muted">
              {next ? tr('本批记录没有匹配的命令', 'No matches in this batch')
                : tr('没有匹配的命令记录', 'No matching commands')}
            </p>}
            {next && <div className="flex justify-center p-3">
              <Button variant="outline" size="sm" onClick={() => setSearch({ query: search.query, before: next })}>
                {tr('继续检索更早的记录', 'Search older entries')}
              </Button>
            </div>}
          </>
        )}
      </div>
    </Modal>
  );
}
