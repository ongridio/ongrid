import { useEffect, useState } from 'react';
import { FlaskConical } from 'lucide-react';
import { listSettings, setSetting } from '@/api/settings';
import { Card } from '@/components/ui';
import { Switch } from '@/components/ui/Switch';
import { useI18n } from '@/i18n/locale';
import { useAssistantPage } from '@/lib/assistantPage';

const key = 'tool_result_storage_enabled';

export default function SettingsLabs() {
  const { tr } = useI18n();
  const [enabled, setEnabled] = useState<boolean | null>(null);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState('');
  useAssistantPage('实验室', 'Labs', { tool_result_storage_enabled: enabled });

  useEffect(() => {
    let active = true;
    listSettings('agent').then(({ items }) => {
      if (active) setEnabled(items.find((item) => item.key === key)?.value === 'true');
    }).catch((err: Error) => {
      if (active) setError(err.message);
    });
    return () => { active = false; };
  }, []);

  async function toggle(next: boolean) {
    setSaving(true);
    setError('');
    try {
      await setSetting('agent', key, String(next), false);
      setEnabled(next);
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setSaving(false);
    }
  }

  return (
    <Card className="p-5">
      <div className="flex items-center justify-between gap-4">
        <div className="flex min-w-0 items-center gap-2">
          <FlaskConical aria-hidden size={14} className="shrink-0 text-zinc-400" />
          <h2 id="result-storage-label" className="text-sm font-medium text-zinc-100">
            {tr('大结果存储', 'Store large tool results')}
          </h2>
        </div>
        <Switch aria-labelledby="result-storage-label" aria-describedby="result-storage-description"
          checked={enabled === true} disabled={enabled === null || saving} onCheckedChange={(next) => void toggle(next)} />
      </div>
      <p id="result-storage-description" className="mt-2 text-xs leading-relaxed text-zinc-500">
        {tr('默认直接将完整工具结果发给模型。开启后，助理保存工具结果，并按需读取大结果。设置对所有用户的新对话轮次生效。',
          'By default, the model receives full tool results directly. Enable storage to let the assistant save tool results and read large outputs on demand. Applies to new chat turns for all users.')}
      </p>
      {enabled === null && !error && <p role="status" className="mt-2 text-xs text-zinc-500">{tr('加载中…', 'Loading…')}</p>}
      {error && <p role="alert" className="mt-2 text-xs text-red-400">{error}</p>}
    </Card>
  );
}
