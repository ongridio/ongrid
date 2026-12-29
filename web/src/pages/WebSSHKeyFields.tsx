import { useEffect, useRef, useState } from 'react';
import { Check, Copy, FileKey, Upload } from 'lucide-react';
import { Button, Input, Label, Textarea } from '@/components/ui';
import { useI18n } from '@/i18n/locale';

const maxKeyBytes = 32 * 1024;

export function PrivateKeyInput({ onChange, onError }: {
  onChange(value: string): void;
  onError(message: string | null): void;
}) {
  const { tr } = useI18n();
  const fileRef = useRef<HTMLInputElement>(null);
  const reader = useRef<FileReader | null>(null);
  const [name, setName] = useState('');
  const [reading, setReading] = useState(false);
  useEffect(() => () => reader.current?.abort(), []);

  const tooLarge = tr('私钥文件不能超过 32 KiB。', 'Private keys must be at most 32 KiB.');
  const accept = (text: string, filename?: string) => {
    const value = text.trim();
    if (new TextEncoder().encode(value).length > maxKeyBytes) return onError(tooLarge);
    if (/^(ssh-|ecdsa-|sk-|-----BEGIN (RSA )?PUBLIC KEY)/.test(value)) {
      return onError(tr('这是公钥。请选择对应的私钥文件，通常没有 .pub 后缀。', 'This is a public key. Choose its private key file, usually without .pub.'));
    }
    if (!/^-----BEGIN (?:OPENSSH |RSA |EC )?PRIVATE KEY-----/.test(value)) {
      return onError(tr('请选择或粘贴完整的 OpenSSH 或 PEM 私钥。', 'Choose or paste a complete OpenSSH or PEM private key.'));
    }
    onError(null);
    onChange(value);
    setName(filename || tr('已粘贴私钥', 'Private key pasted'));
  };

  const read = (file: File) => {
    if (file.size > maxKeyBytes) return onError(tooLarge);
    const next = new FileReader();
    reader.current = next;
    setReading(true);
    next.onload = () => {
      reader.current = null;
      setReading(false);
      accept(String(next.result), file.name);
    };
    next.onerror = () => {
      reader.current = null;
      setReading(false);
      onError(tr('无法读取私钥文件。', 'Could not read the private key file.'));
    };
    next.readAsText(file);
  };

  return (
    <div className="space-y-1.5">
      <div className="flex items-center justify-between gap-2">
        <Label htmlFor={name ? undefined : 'webssh-key'} className="text-xs text-zinc-400">
          {tr('SSH 私钥', 'SSH private key')}
        </Label>
        <div hidden>
          <Input
            ref={fileRef}
            type="file"
            aria-label={tr('选择私钥文件', 'Choose private key file')}
            onChange={(event) => {
              const file = event.target.files?.[0];
              event.target.value = '';
              if (file) read(file);
            }}
          />
        </div>
        {name ? (
          <Button variant="subtle" size="sm" onClick={() => { onChange(''); setName(''); }}>
            {tr('清除', 'Clear')}
          </Button>
        ) : (
          <Button variant="outline" size="sm" disabled={reading} onClick={() => fileRef.current?.click()}>
            <Upload size={13} />{tr('选择文件', 'Choose file')}
          </Button>
        )}
      </div>
      {name ? (
        <div role="status" className="flex items-center gap-2 rounded-md border border-border px-3 py-2 text-xs">
          <FileKey size={14} className="shrink-0" />
          <span className="truncate">{name}</span>
        </div>
      ) : (
        <Textarea
          id="webssh-key"
          rows={2}
          className="w-full resize-none font-mono text-xs"
          autoComplete="off"
          spellCheck={false}
          autoCorrect="off"
          autoCapitalize="off"
          placeholder={tr('在此粘贴 OpenSSH 或 PEM 私钥', 'Paste an OpenSSH or PEM private key')}
          value=""
          disabled={reading}
          onChange={(event) => accept(event.target.value)}
        />
      )}
      <p className="text-xs leading-4 text-zinc-400">
        {tr('连接时会将私钥和口令发送给 Manager。请通过 HTTPS 使用专用私钥。', 'Manager receives the private key and passphrase when you connect. Use a dedicated key over HTTPS.')}
      </p>
    </div>
  );
}

export function PublicKeyPanel({ publicKey, user }: { publicKey: string; user: string }) {
  const { tr } = useI18n();
  const [copied, setCopied] = useState(false);
  const text = useRef<HTMLTextAreaElement>(null);
  const copy = async () => {
    try {
      await navigator.clipboard.writeText(publicKey);
      setCopied(true);
    } catch {
      text.current?.select();
    }
  };
  return (
    <div className="space-y-1.5">
      <div className="flex items-center justify-between gap-2">
        <Label htmlFor="webssh-public" className="text-xs text-zinc-400">{tr('SSH 公钥', 'SSH public key')}</Label>
        <Button variant="outline" size="sm" onClick={() => void copy()}>
          {copied ? <Check size={13} /> : <Copy size={13} />}
          {copied ? tr('已复制', 'Copied') : tr('复制公钥', 'Copy public key')}
        </Button>
      </div>
      <Textarea id="webssh-public" ref={text} readOnly rows={3} value={publicKey} className="w-full font-mono text-xs" onFocus={(e) => e.target.select()} />
      <p className="break-words text-xs leading-5 text-zinc-400">
        {tr(`首次连接前，将此公钥添加到目标机 ${user} 账户的 ~/.ssh/authorized_keys。`,
          `Before connecting, add this public key to ~/.ssh/authorized_keys for ${user} on the target host.`)}
      </p>
    </div>
  );
}
