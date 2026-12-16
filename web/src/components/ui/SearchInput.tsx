import { Label, Input } from '@/components/ui';
import { useEffect, useState } from 'react';
import { Search } from 'lucide-react';

export function SearchInput({
  value,
  onChange,
  label,
  placeholder,
  autoFocus = false,
}: {
  value: string;
  onChange: (value: string) => void;
  // label 永远是无障碍名（`aria-label`），8 字段全量；placeholder 只是**看得见的
  // 提示**，可以短（r44 / UI-07②：台账那条占位文字太长，1440 下把输入框挤没了）。
  label: string;
  placeholder?: string;
  autoFocus?: boolean;
}) {
  const [draft, setDraft] = useState(value);
  useEffect(() => setDraft(value), [value]);
  useEffect(() => {
    if (draft === value) return;
    const timer = setTimeout(() => onChange(draft), 300);
    return () => clearTimeout(timer);
  }, [draft, value, onChange]);
  return (
    <Label className="relative block min-w-40 flex-1">
      <Search size={14} className="pointer-events-none absolute left-3 top-1/2 -translate-y-1/2 text-zinc-500" />
      <Input
        // r44 / UI-07①：`type="search"` 让浏览器给出原生清除按钮，读屏与自动化
        // 也据此把它认成搜索框（`role=searchbox`）。`title` 保留全量 label，鼠标
        // 悬停仍能看到"能搜哪 8 个字段"。
        type="search"
        aria-label={label}
        placeholder={placeholder ?? label}
        title={label}
        autoFocus={autoFocus}
        className="w-full pl-9 pr-3"
        value={draft}
        onChange={(e) => setDraft(e.target.value)}
        onKeyDown={(e) => {
          if (e.key === 'Enter') onChange(draft);
        }}
      />
    </Label>
  );
}
