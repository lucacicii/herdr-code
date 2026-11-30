import { useCallback, useState } from 'react';
import { ArrowUp, CornerDownRight, Folder } from 'lucide-react';
import { api } from '../lib/api';

interface DirEntry {
  name: string;
  path: string;
}

interface DirectoryPickerProps {
  value: string;
  onChange: (path: string) => void;
  placeholder?: string;
  autoFocus?: boolean;
  onSubmitShortcut?: () => void;
}

/**
 * Shared path input + Enter-to-browse folder list used when creating a space
 * or launching a session in a project directory.
 */
export function DirectoryPicker({
  value,
  onChange,
  placeholder = '/path/to/project — Enter lists sub-folders',
  autoFocus = false,
  onSubmitShortcut,
}: DirectoryPickerProps) {
  const [browsing, setBrowsing] = useState(false);
  const [browseError, setBrowseError] = useState('');
  const [current, setCurrent] = useState('');
  const [parent, setParent] = useState('');
  const [dirs, setDirs] = useState<DirEntry[]>([]);

  const listDir = useCallback(
    async (target: string) => {
      const wanted = target.trim() || '~';
      setBrowsing(true);
      setBrowseError('');
      try {
        const res = await api.browseLocalDirs(wanted);
        setCurrent(res.current);
        setParent(res.parent);
        setDirs(res.dirs || []);
        onChange(res.current);
      } catch (err) {
        setDirs([]);
        setCurrent('');
        setParent('');
        setBrowseError(err instanceof Error ? err.message : String(err));
      } finally {
        setBrowsing(false);
      }
    },
    [onChange]
  );

  return (
    <div style={{ display: 'flex', flexDirection: 'column', gap: 8 }}>
      <div style={{ display: 'flex', gap: 6 }}>
        <input
          className="input mono"
          autoFocus={autoFocus}
          placeholder={placeholder}
          value={value}
          onChange={(e) => onChange(e.target.value)}
          onKeyDown={(e) => {
            if (e.key !== 'Enter') return;
            e.preventDefault();
            if ((e.metaKey || e.ctrlKey) && onSubmitShortcut) {
              onSubmitShortcut();
            } else {
              void listDir(value);
            }
          }}
        />
        <button
          type="button"
          className="btn"
          onClick={() => void listDir(value)}
          disabled={browsing}
          title="List sub-folders"
        >
          Browse
        </button>
      </div>

      {(browsing || browseError || dirs.length > 0) && (
        <div
          style={{
            border: '1px solid var(--border-subtle)',
            borderRadius: 'var(--radius-sm)',
            maxHeight: 180,
            overflowY: 'auto',
          }}
        >
          <div
            className="mono"
            style={{
              display: 'flex',
              alignItems: 'center',
              gap: 6,
              padding: '6px 8px',
              fontSize: 11,
              color: 'var(--text-muted)',
              borderBottom: '1px solid var(--border-subtle)',
              position: 'sticky',
              top: 0,
              background: 'var(--bg-surface)',
            }}
          >
            <CornerDownRight size={11} />
            <span style={{ flex: 1, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
              {browsing ? 'Listing…' : current || '—'}
            </span>
            {parent && (
              <button
                type="button"
                className="btn btn-ghost btn-icon"
                title="Up one level"
                style={{ width: 18, height: 18 }}
                onClick={() => void listDir(parent)}
              >
                <ArrowUp size={11} />
              </button>
            )}
          </div>

          {browseError && (
            <div style={{ padding: '8px', fontSize: 12, color: 'var(--status-error)' }}>
              {browseError}
            </div>
          )}

          {!browseError && !browsing && dirs.length === 0 && (
            <div style={{ padding: '8px', fontSize: 12, color: 'var(--text-muted)' }}>
              No sub-folders here.
            </div>
          )}

          {dirs.map((d) => (
            <button
              type="button"
              key={d.path}
              onClick={() => void listDir(d.path)}
              title={d.path}
              style={{
                display: 'flex',
                alignItems: 'center',
                gap: 6,
                width: '100%',
                textAlign: 'left',
                padding: '5px 8px',
                background: 'transparent',
                border: 'none',
                color: 'var(--text-primary)',
                fontSize: 12,
                cursor: 'pointer',
              }}
            >
              <Folder size={12} style={{ color: 'var(--text-muted)', flexShrink: 0 }} />
              <span style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
                {d.name}
              </span>
            </button>
          ))}
        </div>
      )}
    </div>
  );
}
