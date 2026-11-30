import { useEffect, useMemo, useState } from 'react';
import { Terminal as TerminalIcon, X } from 'lucide-react';
import { api } from '../lib/api';
import type { TemplateInfo, TerminalInfo, Workspace } from '../types/api';
import { DirectoryPicker } from './DirectoryPicker';

interface NewTerminalModalProps {
  mode?: 'workspace' | 'session';
  workspace?: Workspace | null;
  workspaces?: Workspace[];
  // Where to start when the caller knows better than the space's folder (the tab the
  // person was looking at). Falls back to the workspace path.
  defaultCwd?: string | null;
  onClose: () => void;
  onCreated: (term: TerminalInfo, workspaceId?: string | null) => void;
}

function normalizeFolder(p: string): string {
  return p.trim().replace(/\/+$/, '');
}

function projectNameFromFolder(p: string): string {
  const clean = normalizeFolder(p);
  if (!clean || clean === '~') return '';
  const parts = clean.split('/').filter(Boolean);
  return parts[parts.length - 1] || '';
}

export function NewTerminalModal({
  mode = 'workspace',
  workspace,
  workspaces = [],
  defaultCwd,
  onClose,
  onCreated,
}: NewTerminalModalProps) {
  const isSessionMode = mode === 'session' || !workspace;
  const initialCwd = defaultCwd || workspace?.path || '~';

  const [folder, setFolder] = useState(initialCwd);
  const [templates, setTemplates] = useState<TemplateInfo[]>([]);
  const [name, setName] = useState('');
  const [command, setCommand] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');

  useEffect(() => {
    api
      .listTemplates()
      .then((res) => setTemplates(res.templates || []))
      .catch(() => setTemplates([]));
  }, []);

  const targetCwd = isSessionMode ? folder.trim() : initialCwd;

  const matchedSpace = useMemo(() => {
    if (!isSessionMode) return workspace || null;
    const norm = normalizeFolder(targetCwd);
    if (!norm) return null;
    return (
      workspaces.find(
        (w) => w.space_id && !w.closed && normalizeFolder(w.path) === norm
      ) || null
    );
  }, [isSessionMode, targetCwd, workspace, workspaces]);

  const derivedProjectName = useMemo(
    () => projectNameFromFolder(targetCwd),
    [targetCwd]
  );

  const launch = async (opts: { line?: string; argv?: string[]; name?: string }) => {
    if (busy) return;
    if (isSessionMode && !targetCwd) {
      setError('A project directory is required.');
      return;
    }
    setBusy(true);
    setError('');
    try {
      const shouldAutoSpace = isSessionMode || !workspace?.space_id;
      const res = await api.createTerminal({
        workspace_id: isSessionMode ? matchedSpace?.id : workspace?.id,
        cwd: targetCwd || undefined,
        name: opts.name || undefined,
        line: opts.line || undefined,
        argv: opts.argv,
        auto_space: shouldAutoSpace,
      });
      onCreated(res.terminal, res.workspace_id || matchedSpace?.id || workspace?.id || null);
      onClose();
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="modal-backdrop" onClick={onClose}>
      <div
        className="modal-card"
        onClick={(e) => e.stopPropagation()}
        style={{ width: isSessionMode ? 520 : 460 }}
      >
        <div
          style={{
            display: 'flex',
            alignItems: 'center',
            justifyContent: 'space-between',
            padding: '12px 14px',
            borderBottom: '1px solid var(--border-subtle)',
          }}
        >
          <div style={{ display: 'flex', alignItems: 'center', gap: 8, fontWeight: 600 }}>
            <TerminalIcon size={15} />
            <span>
              {isSessionMode
                ? 'New Session'
                : `New Terminal in ${workspace?.name || 'Workspace'}`}
            </span>
          </div>
          <button className="btn btn-ghost btn-icon" onClick={onClose}>
            <X size={14} />
          </button>
        </div>

        <div style={{ padding: 14, display: 'flex', flexDirection: 'column', gap: 12 }}>
          {isSessionMode ? (
            <div style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
              <DirectoryPicker
                value={folder}
                onChange={setFolder}
                autoFocus
                placeholder="/path/to/project — Enter lists sub-folders"
                onSubmitShortcut={() =>
                  void launch({ line: command.trim() || undefined, name: name.trim() || undefined })
                }
              />
              <div style={{ fontSize: 11.5, color: 'var(--text-muted)' }}>
                {matchedSpace
                  ? `Will join existing space "${matchedSpace.name}".`
                  : derivedProjectName
                    ? `Will auto-create space "${derivedProjectName}".`
                    : 'Will auto-create a space named after the selected folder.'}
              </div>
            </div>
          ) : (
            <div
              className="mono"
              style={{
                fontSize: 11.5,
                color: 'var(--text-secondary)',
                overflow: 'hidden',
                textOverflow: 'ellipsis',
                whiteSpace: 'nowrap',
              }}
              title={targetCwd}
            >
              Starts in {targetCwd}
            </div>
          )}

          <div style={{ display: 'flex', flexWrap: 'wrap', gap: 6 }}>
            <button
              className="btn"
              disabled={busy}
              onClick={() => void launch({ name: name.trim() || undefined })}
            >
              Default Shell
            </button>
            <button
              className="btn"
              disabled={busy}
              onClick={() => void launch({ line: 'claude', name: name.trim() || undefined })}
            >
              claude
            </button>
            <button
              className="btn"
              disabled={busy}
              onClick={() => void launch({ line: 'codex', name: name.trim() || undefined })}
            >
              codex
            </button>
            <button
              className="btn"
              disabled={busy}
              onClick={() => void launch({ line: 'pi', name: name.trim() || undefined })}
            >
              pi
            </button>
            <button
              className="btn"
              disabled={busy}
              onClick={() => void launch({ line: 'omp', name: name.trim() || undefined })}
            >
              omp
            </button>
            {templates.map((tpl) => (
              <button
                key={tpl.name}
                className="btn"
                disabled={busy}
                onClick={() =>
                  void launch({
                    argv: tpl.argv,
                    line: tpl.argv?.length ? undefined : tpl.name,
                    name: name.trim() || undefined,
                  })
                }
              >
                {tpl.name}
              </button>
            ))}
          </div>

          <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
            <input
              className="input"
              placeholder="Optional session name (e.g. backend-agent)"
              value={name}
              onChange={(e) => setName(e.target.value)}
            />
            <input
              className="input mono"
              placeholder="Custom command (leave empty for default shell)"
              value={command}
              onChange={(e) => setCommand(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === 'Enter') {
                  void launch({ line: command.trim() || undefined, name: name.trim() || undefined });
                }
              }}
            />
          </div>

          {error && <div style={{ fontSize: 12, color: 'var(--status-error)' }}>{error}</div>}

          <div style={{ display: 'flex', justifyContent: 'flex-end', gap: 8 }}>
            <button className="btn" onClick={onClose} disabled={busy}>
              Cancel
            </button>
            <button
              className="btn btn-primary"
              disabled={busy}
              onClick={() =>
                void launch({ line: command.trim() || undefined, name: name.trim() || undefined })
              }
            >
              {busy ? 'Launching...' : isSessionMode ? 'Launch Session' : 'Launch Terminal'}
            </button>
          </div>
        </div>
      </div>
    </div>
  );
}
