import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { CenterCodePane } from './components/CenterCodePane';
import { FileDock } from './components/FileDock';
import { NewTerminalModal } from './components/NewTerminalModal';
import { QuickOpenModal } from './components/QuickOpenModal';
import { RightTerminalPane, type RightTerminalPaneHandle } from './components/RightTerminalPane';
import { SettingsModal } from './components/SettingsModal';
import { SessionsSidebar } from './components/SessionsSidebar';
import { SpaceHistoryDrawer } from './components/SpaceHistoryDrawer';
import { SessionsDrawer } from './components/SessionsDrawer';
import { NewSpaceModal } from './components/NewSpaceModal';
import { TopBar } from './components/TopBar';
import { api, initTokenFromEnv, setAuthToken, wsUrl } from './lib/api';
import { formatLineAnchor } from './lib/references';
import {
  loadTerminalFontConfig,
  saveTerminalFontConfig,
  type TerminalFontConfig,
} from './lib/terminalFont';
import type {
  CenterTab,
  FileContent,
  HerdrSpace,
  RepoStatus,
  TerminalInfo,
  Workspace,
} from './types/api';

interface BeforeInstallPromptEvent extends Event {
  prompt: () => Promise<void>;
  userChoice: Promise<{ outcome: 'accepted' | 'dismissed' }>;
}

export function App() {
  const [theme, setTheme] = useState<'light' | 'dark'>(() => {
    const saved = localStorage.getItem('herdr_code_theme');
    return saved === 'dark' ? 'dark' : 'light';
  });
  const [terminalFont, setTerminalFont] = useState<TerminalFontConfig>(() =>
    loadTerminalFontConfig()
  );

  useEffect(() => {
    saveTerminalFontConfig(terminalFont);
  }, [terminalFont]);

  const [authNeeded, setAuthNeeded] = useState(false);
  const [tokenInput, setTokenInput] = useState('');

  const [hcConnected, setHcConnected] = useState(false);
  // Reachability of the herdr-code server itself, which is a different failure
  // from the hc daemon being down: when the server is gone every /api call
  // fails, and the UI would otherwise look like a workbench that simply has no
  // spaces or terminals.
  const [serverOnline, setServerOnline] = useState(true);

  const [workspaces, setWorkspaces] = useState<Workspace[]>([]);
  const [activeWorkspaceId, setActiveWorkspaceId] = useState<string | null>(() =>
    localStorage.getItem('herdr_code_ws')
  );
  const [allTerminals, setAllTerminals] = useState<TerminalInfo[]>([]);
  const [herdrSpaces, setHerdrSpaces] = useState<HerdrSpace[]>([]);
  const [herdrColors, setHerdrColors] = useState<Record<string, string>>({});
  const [focusedTerminalAddress, setFocusedTerminalAddress] = useState<string | null>(null);
  // Herdr.app keeps closed terminals in its spaces; matching that view is opt-in here.
  const [includeFinished, setIncludeFinished] = useState(
    () => localStorage.getItem('herdr_code_include_finished') === '1'
  );
  const [terminalFocusReq, setTerminalFocusReq] = useState<{
    address: string;
    wsId: string | null;
    seq: number;
  } | null>(null);
  const [repoStatus, setRepoStatus] = useState<RepoStatus | null>(null);

  const [tabs, setTabs] = useState<CenterTab[]>([]);
  const [activeTabId, setActiveTabId] = useState<string | null>(null);
  const [filesByPath, setFilesByPath] = useState<Record<string, FileContent>>({});

  const terminalPaneRef = useRef<RightTerminalPaneHandle>(null);

  const [refreshSignal, setRefreshSignal] = useState(0);
  const [showQuickOpen, setShowQuickOpen] = useState(false);
  const [showNewTerminal, setShowNewTerminal] = useState(false);
  const [newTerminalMode, setNewTerminalMode] = useState<'workspace' | 'session'>('workspace');
  // Directory the new-terminal dialog should start in: the focused tab's own cwd
  // when it has one, so a terminal opened from a tab lands where that tab lives.
  const [newTerminalCwd, setNewTerminalCwd] = useState<string | null>(null);
  const [historyWorkspaceId, setHistoryWorkspaceId] = useState<string | null>(null);
  // Every space's conversations in one list, reached from the sessions header.
  const [showAllSessions, setShowAllSessions] = useState(false);
  const [showNewSpace, setShowNewSpace] = useState(false);
  const [showSettings, setShowSettings] = useState(false);
  const [settingsPromptReason, setSettingsPromptReason] = useState<string | undefined>(undefined);
  const [codePaneOpen, setCodePaneOpen] = useState(false);
  const checkedDepsOnBootRef = useRef(false);
  const [installPrompt, setInstallPrompt] = useState<BeforeInstallPromptEvent | null>(null);

  // Column widths in pixels (left fixed, center flex, right fixed)
  const [leftWidth, setLeftWidth] = useState(280);
  const [rightWidth, setRightWidth] = useState(520);
  const dragRef = useRef<{ side: 'left' | 'right'; startX: number; startW: number } | null>(null);

  useEffect(() => {
    initTokenFromEnv();
  }, []);

  useEffect(() => {
    document.documentElement.setAttribute('data-theme', theme);
    localStorage.setItem('herdr_code_theme', theme);
    const meta = document.querySelector('meta[name="theme-color"]');
    if (meta) {
      meta.setAttribute('content', theme === 'dark' ? '#0a0a0a' : '#ffffff');
    }
  }, [theme]);

  useEffect(() => {
    const onBeforeInstall = (e: Event) => {
      e.preventDefault();
      setInstallPrompt(e as BeforeInstallPromptEvent);
    };
    const onInstalled = () => {
      setInstallPrompt(null);
    };
    window.addEventListener('beforeinstallprompt', onBeforeInstall);
    window.addEventListener('appinstalled', onInstalled);
    return () => {
      window.removeEventListener('beforeinstallprompt', onBeforeInstall);
      window.removeEventListener('appinstalled', onInstalled);
    };
  }, []);

  const dataSignatureRef = useRef('');
  const refreshTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  const refreshData = useCallback(async () => {
    try {
      const h = await api.health();
      setServerOnline(true);
      setHcConnected(h.hc_connected);

      const [wsRes, termRes, herdrRes] = await Promise.all([
        api.listWorkspaces(includeFinished),
        api.listTerminals().catch(() => ({ terminals: [] as TerminalInfo[] })),
        api.herdrSpaces().catch(() => ({ spaces: [] as HerdrSpace[], colors: {} as Record<string, string> })),
      ]);
      setAuthNeeded(false);
      // hc pushes ~25 events/s (agent status, spinner frames, PTY activity). Most of
      // them carry no change our tree cares about; re-rendering the whole app on each
      // one makes rows, tabs and the terminal pane strobe. Only commit state when the
      // snapshot actually differs.
      const signature = JSON.stringify([
        wsRes.workspaces,
        termRes.terminals || [],
        herdrRes.spaces || [],
        herdrRes.colors || {},
      ]);
      if (signature === dataSignatureRef.current) {
        return;
      }
      dataSignatureRef.current = signature;
      setWorkspaces(wsRes.workspaces);
      setAllTerminals(termRes.terminals || []);
      setHerdrSpaces(herdrRes.spaces || []);
      setHerdrColors(herdrRes.colors || {});

      setActiveWorkspaceId((prev) => {
        if (prev && wsRes.workspaces.some((w) => w.id === prev)) return prev;
        return wsRes.workspaces[0]?.id || null;
      });
    } catch (err) {
      const msg = err instanceof Error ? err.message : '';
      if (msg.toLowerCase().includes('unauthorized') || msg.includes('401')) {
        setAuthNeeded(true);
        setServerOnline(true);
        return;
      }
      // Network error or 5xx: the workbench server is not answering. Keep the
      // shell on screen but say so, instead of rendering empty lists that read
      // like "you have no spaces and no terminals".
      setServerOnline(false);
      setHcConnected(false);
    }
  }, [includeFinished]);

  useEffect(() => {
    localStorage.setItem('herdr_code_include_finished', includeFinished ? '1' : '0');
  }, [includeFinished]);

  useEffect(() => {
    void refreshData();
  }, [refreshData]);

  // Heartbeat. While connected it is a light /api/health probe, so losing the
  // server flips the UI into its offline state instead of leaving stale data on
  // screen; while offline it retries the full refresh every 2s, so the page comes
  // back on its own once the server is running again (no manual reload).
  useEffect(() => {
    if (authNeeded) return;
    const timer = setInterval(
      () => {
        if (serverOnline) {
          void api.health().catch(() => setServerOnline(false));
        } else {
          void refreshData();
        }
      },
      serverOnline ? 5000 : 2000
    );
    return () => clearInterval(timer);
  }, [serverOnline, authNeeded, refreshData]);

  // Coalesce the hc event firehose into at most one refresh per burst window.
  const refreshDataRef = useRef(refreshData);
  refreshDataRef.current = refreshData;

  const scheduleRefresh = useCallback(() => {
    if (refreshTimerRef.current !== null) return;
    refreshTimerRef.current = setTimeout(() => {
      refreshTimerRef.current = null;
      void refreshDataRef.current();
    }, 250);
  }, []);

  useEffect(() => {
    return () => {
      if (refreshTimerRef.current !== null) {
        clearTimeout(refreshTimerRef.current);
        refreshTimerRef.current = null;
      }
    };
  }, []);

  // Option A: Auto-check Herdr dependencies on initial load; if missing or daemon stopped, open Settings automatically
  useEffect(() => {
    if (authNeeded || checkedDepsOnBootRef.current) return;
    let cancelled = false;
    void api
      .getDependencies()
      .then((deps) => {
        if (cancelled) return;
        checkedDepsOnBootRef.current = true;
        if (!deps.hc_cli.installed) {
          setSettingsPromptReason(
            'herdr-core (hc) is not installed yet. Click "Install herdr-core" below to install and start it automatically.'
          );
          setShowSettings(true);
        } else if (!deps.hc_daemon.running) {
          setSettingsPromptReason(
            'herdr-core Daemon is not running. Click "Start Daemon" below to connect live terminals.'
          );
          setShowSettings(true);
        }
      })
      .catch(() => {});
    return () => {
      cancelled = true;
    };
  }, [authNeeded]);

  const activeWorkspace = workspaces.find((w) => w.id === activeWorkspaceId) || null;
  const historyWorkspace = historyWorkspaceId
    ? workspaces.find((w) => w.id === historyWorkspaceId) || null
    : null;
  // A space row can carry closed terminals (history); panes only attach live ones.
  const activeWorkspaceLiveTerminals = useMemo(
    () => (activeWorkspace?.terminals || []).filter((t) => t.state === 'live'),
    [activeWorkspace]
  );

  useEffect(() => {
    if (activeWorkspaceId) {
      localStorage.setItem('herdr_code_ws', activeWorkspaceId);
    }
  }, [activeWorkspaceId]);

  const refreshGit = useCallback(async () => {
    if (!activeWorkspaceId) {
      setRepoStatus(null);
      return;
    }
    try {
      const st = await api.gitStatus(activeWorkspaceId);
      setRepoStatus(st);
    } catch {
      setRepoStatus(null);
    }
  }, [activeWorkspaceId]);

  // Switch fsnotify watcher & clear workspace-specific tabs when workspace changes
  const prevWsRef = useRef<string | null>(null);
  useEffect(() => {
    if (!activeWorkspaceId) return;
    if (prevWsRef.current && prevWsRef.current !== activeWorkspaceId) {
      setTabs([]);
      setActiveTabId(null);
      setFilesByPath({});
    }
    prevWsRef.current = activeWorkspaceId;
    void api.watchWorkspace(activeWorkspaceId).catch(() => {});
    void refreshGit();
  }, [activeWorkspaceId, refreshGit]);

  // Global Events WebSocket (hc events + fs.changed)
  useEffect(() => {
    if (authNeeded) return;
    let closed = false;
    let ws: WebSocket | null = null;
    let retryTimer: ReturnType<typeof setTimeout> | null = null;

    const connect = () => {
      if (closed) return;
      ws = new WebSocket(wsUrl('/ws/events'));
      ws.onmessage = (ev) => {
        try {
          const msg = JSON.parse(ev.data);
          if (
            msg.type === 'hc.connected' ||
            msg.type === 'hc.disconnected' ||
            msg.type === 'hc.snapshot' ||
            msg.type === 'hc.event' ||
            (typeof msg.type === 'string' && msg.type.startsWith('herdr.'))
          ) {
            scheduleRefresh();
          } else if (msg.type === 'fs.changed') {
            setRefreshSignal((n) => n + 1);
            void refreshGit();
            const changedPaths: string[] = msg.paths || [];
            if (activeWorkspaceId && changedPaths.length > 0) {
              for (const p of changedPaths) {
                setFilesByPath((prev) => {
                  if (!prev[p]) return prev;
                  void api.readFile(activeWorkspaceId, p).then((fc) => {
                    setFilesByPath((curr) => ({ ...curr, [p]: fc }));
                  }).catch(() => {});
                  return prev;
                });
              }
            }
          }
        } catch {
          // ignore
        }
      };
      ws.onopen = () => {
        // A reconnect means the server is back; pull a fresh snapshot now instead
        // of waiting for the next hc event to arrive.
        void refreshDataRef.current();
      };
      ws.onclose = () => {
        if (!closed) {
          retryTimer = setTimeout(connect, 2000);
        }
      };
    };

    connect();
    return () => {
      closed = true;
      if (retryTimer) clearTimeout(retryTimer);
      ws?.close();
    };
  }, [authNeeded, refreshData, refreshGit, activeWorkspaceId, scheduleRefresh]);

  // Cmd+P quick open
  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'p') {
        if (!activeWorkspaceId) return;
        e.preventDefault();
        setShowQuickOpen(true);
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [activeWorkspaceId]);

  // Column resizer drag
  useEffect(() => {
    const onMove = (e: MouseEvent) => {
      const d = dragRef.current;
      if (!d) return;
      if (d.side === 'left') {
        setLeftWidth(Math.max(180, Math.min(460, d.startW + (e.clientX - d.startX))));
      } else {
        setRightWidth(Math.max(280, Math.min(960, d.startW - (e.clientX - d.startX))));
      }
    };
    const onUp = () => {
      dragRef.current = null;
    };
    window.addEventListener('mousemove', onMove);
    window.addEventListener('mouseup', onUp);
    return () => {
      window.removeEventListener('mousemove', onMove);
      window.removeEventListener('mouseup', onUp);
    };
  }, []);

  const openFile = useCallback(
    async (path: string, line?: number) => {
      if (!activeWorkspaceId) return;
      const tabId = `code:${path}`;
      setTabs((prev) => {
        const existing = prev.find((t) => t.id === tabId);
        if (existing) {
          return prev.map((t) =>
            t.id === tabId && t.kind === 'code'
              ? { ...t, highlightStart: line, highlightEnd: line }
              : t
          );
        }
        return [
          ...prev,
          { id: tabId, kind: 'code', path, highlightStart: line, highlightEnd: line },
        ];
      });
      setActiveTabId(tabId);
      setCodePaneOpen(true);

      try {
        const fc = await api.readFile(activeWorkspaceId, path);
        setFilesByPath((prev) => ({ ...prev, [path]: fc }));
      } catch {
        // ignore unreadable path (e.g. broken terminal link)
      }
    },
    [activeWorkspaceId]
  );

  // Terminal links go to the desktop instead of the code pane: Finder selects the file
  // (or opens the folder), so relative paths are resolved against the workspace first.
  const openInOS = useCallback(
    async (path: string) => {
      const resolved =
        path.startsWith('/') || path.startsWith('~')
          ? path
          : activeWorkspace?.path
            ? `${activeWorkspace.path}/${path.replace(/^\.\//, '')}`
            : path;
      try {
        await api.revealPath(resolved);
      } catch {
        // ignore unreadable path (e.g. broken terminal link)
      }
    },
    [activeWorkspace?.path]
  );

  const pasteIntoFocusedTerminal = useCallback((text: string) => {
    terminalPaneRef.current?.pasteText(text);
  }, []);

  const addFileRef = (path: string) => {
    pasteIntoFocusedTerminal(`@${path} `);
  };

  const addLineRef = (path: string, startLine: number, endLine: number) => {
    pasteIntoFocusedTerminal(`${formatLineAnchor(path, startLine, endLine)} `);
  };

  const addSnippetRef = (
    path: string,
    startLine: number,
    endLine: number,
    snippet: string,
    language: string
  ) => {
    const anchor = formatLineAnchor(path, startLine, endLine);
    pasteIntoFocusedTerminal(`${anchor}\n\`\`\`${language || ''}\n${snippet}\n\`\`\`\n`);
  };

  const addReviewComment = (path: string, startLine: number, endLine: number, text: string) => {
    const anchor = formatLineAnchor(path, startLine, endLine);
    pasteIntoFocusedTerminal(`- ${anchor}: ${text}\n`);
  };

  const activeTab = tabs.find((t) => t.id === activeTabId) || null;
  const activeFilePath = activeTab?.kind === 'code' ? activeTab.path : null;

  if (authNeeded) {
    return (
      <div className="wb-root" style={{ alignItems: 'center', justifyContent: 'center' }}>
        <div className="modal-card" style={{ width: 380, padding: 20, gap: 12 }}>
          <div style={{ fontWeight: 600, fontSize: 14 }}>Authentication Required</div>
          <input
            className="input mono"
            type="password"
            placeholder="Bearer token"
            value={tokenInput}
            onChange={(e) => setTokenInput(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === 'Enter' && tokenInput.trim()) {
                setAuthToken(tokenInput.trim());
                void refreshData();
              }
            }}
          />
          <button
            className="btn btn-primary"
            onClick={() => {
              setAuthToken(tokenInput.trim());
              void refreshData();
            }}
          >
            Connect
          </button>
        </div>
      </div>
    );
  }

  return (
    <div className="wb-root">
      <TopBar
        activeWorkspace={activeWorkspace}
        repoStatus={repoStatus}
        hcConnected={hcConnected}
        serverOnline={serverOnline}
        theme={theme}
        codePaneOpen={codePaneOpen}
        codeTabCount={tabs.length}
        onOpenQuickSearch={() => setShowQuickOpen(true)}
        onToggleCodePane={() => setCodePaneOpen((v) => !v)}
        onOpenSettings={() => {
          setSettingsPromptReason(undefined);
          setShowSettings(true);
        }}
        onToggleTheme={() => setTheme((t) => (t === 'light' ? 'dark' : 'light'))}
      />

      <main className="wb-main">
        <aside className="wb-col" style={{ width: leftWidth, flexShrink: 0 }}>
          <SessionsSidebar
            workspaces={workspaces}
            activeWorkspaceId={activeWorkspace?.id || null}
            allTerminals={allTerminals}
            focusedTerminalAddress={focusedTerminalAddress}
            herdrSpaces={herdrSpaces}
            herdrColors={herdrColors}
            onSelectWorkspace={setActiveWorkspaceId}
            onFocusSession={(address, wsId) => {
              if (wsId && wsId !== activeWorkspaceId) {
                setActiveWorkspaceId(wsId);
              }
              setTerminalFocusReq((prev) => ({
                address,
                wsId: wsId ?? activeWorkspaceId,
                seq: (prev?.seq || 0) + 1,
              }));
            }}
            onTerminalsMutated={() => void refreshData()}
            onOpenHistory={(wsId) => setHistoryWorkspaceId(wsId)}
            onOpenAllSessions={() => setShowAllSessions(true)}
            onOpenNewSpace={() => setShowNewSpace(true)}
            onOpenNewSession={() => {
              setNewTerminalMode('session');
              setNewTerminalCwd(activeWorkspace?.path ?? null);
              setShowNewTerminal(true);
            }}
            includeFinished={includeFinished}
            onToggleIncludeFinished={() => setIncludeFinished((v) => !v)}
          />
        </aside>

        <div
          className="wb-resizer"
          onMouseDown={(e) => {
            dragRef.current = { side: 'left', startX: e.clientX, startW: leftWidth };
          }}
        />

        <section className="wb-col" style={{ flex: 1, minWidth: 320 }}>
          <RightTerminalPane
            ref={terminalPaneRef}
            workspaceTerminals={activeWorkspaceLiveTerminals}
            allTerminals={allTerminals}
            serverOnline={serverOnline}
            activeWorkspaceId={activeWorkspace?.id ?? null}
            activeWorkspacePath={activeWorkspace?.path}
            focusRequest={terminalFocusReq}
            theme={theme}
            terminalFont={terminalFont}
            onFocusedTerminalChange={setFocusedTerminalAddress}
            onAddPathChip={addFileRef}
            onOpenPath={(p) => void openInOS(p)}
            onOpenNewTerminal={(cwd) => {
              setNewTerminalMode(activeWorkspace ? 'workspace' : 'session');
              setNewTerminalCwd(cwd ?? null);
              setShowNewTerminal(true);
            }}
            onTerminalsMutated={() => void refreshData()}
          />
        </section>

        {codePaneOpen && (
          <>
            <div
              className="wb-resizer"
              onMouseDown={(e) => {
                dragRef.current = { side: 'right', startX: e.clientX, startW: rightWidth };
              }}
            />

            <aside className="wb-col" style={{ width: rightWidth, flexShrink: 0, minWidth: 260 }}>
              <CenterCodePane
                workspaceId={activeWorkspaceId}
                tabs={tabs}
                activeTabId={activeTabId}
                filesByPath={filesByPath}
                theme={theme}
                onSelectTab={setActiveTabId}
                onCloseTab={(id) => {
                  setTabs((prev) => {
                    const next = prev.filter((t) => t.id !== id);
                    if (activeTabId === id) {
                      setActiveTabId(next[next.length - 1]?.id || null);
                    }
                    if (next.length === 0) {
                      setCodePaneOpen(false);
                    }
                    return next;
                  });
                }}
                onCollapse={() => setCodePaneOpen(false)}
                onOpenQuickSearch={() => setShowQuickOpen(true)}
                onAddFileRef={addFileRef}
                onAddLineRef={addLineRef}
                onAddSnippetRef={addSnippetRef}
                onAddReviewComment={addReviewComment}
              />
            </aside>
          </>
        )}
      </main>

      <FileDock
        workspace={activeWorkspace}
        repoStatus={repoStatus}
        activeFilePath={activeFilePath}
        refreshSignal={refreshSignal}
        onOpenFile={(p) => void openFile(p)}
        onInsertReferencePath={addFileRef}
        onOpenQuickSearch={() => setShowQuickOpen(true)}
      />

      {showQuickOpen && activeWorkspaceId && (
        <QuickOpenModal
          workspaceId={activeWorkspaceId}
          onClose={() => setShowQuickOpen(false)}
          onSelectFile={(p) => void openFile(p)}
        />
      )}

      {showNewTerminal && (
        <NewTerminalModal
          mode={newTerminalMode}
          workspace={activeWorkspace}
          workspaces={workspaces}
          defaultCwd={newTerminalCwd}
          onClose={() => setShowNewTerminal(false)}
          onCreated={(term, createdWsId) => {
            const targetWsId = createdWsId ?? activeWorkspace?.id ?? null;
            if (targetWsId && targetWsId !== activeWorkspaceId) {
              setActiveWorkspaceId(targetWsId);
            }
            void refreshData().then(() => {
              if (term.address) {
                setTerminalFocusReq({
                  address: term.address,
                  wsId: targetWsId,
                  seq: Date.now(),
                });
              }
            });
          }}
        />
      )}

      {historyWorkspace && (
        <SpaceHistoryDrawer
          workspace={historyWorkspace}
          theme={theme}
          terminalFont={terminalFont}
          onClose={() => setHistoryWorkspaceId(null)}
          onResumed={(term) => {
            void refreshData().then(() => {
              if (term.address) {
                setTerminalFocusReq({
                  address: term.address,
                  wsId: historyWorkspace.id,
                  seq: Date.now(),
                });
              }
            });
          }}
        />
      )}

      {showNewSpace && (
        <NewSpaceModal
          defaultFolder={activeWorkspace?.path ?? null}
          onClose={() => setShowNewSpace(false)}
          onCreated={(spaceId) => {
            // The row id is a hash of the space id, so ask the server for the list
            // and select the row that carries this space.
            void api.listWorkspaces(includeFinished).then((res) => {
              const row = res.workspaces.find((w) => w.space_id === spaceId);
              void refreshData().then(() => {
                if (row) setActiveWorkspaceId(row.id);
              });
            });
          }}
        />
      )}

      {showAllSessions && (
        <SessionsDrawer
          workspaces={workspaces}
          onClose={() => setShowAllSessions(false)}
          onOpenSpace={(wsId) => {
            setShowAllSessions(false);
            setHistoryWorkspaceId(wsId);
          }}
        />
      )}

      {showSettings && (
        <SettingsModal
          theme={theme}
          terminalFont={terminalFont}
          canInstallPWA={Boolean(installPrompt)}
          autoPromptReason={settingsPromptReason}
          onChangeTerminalFont={setTerminalFont}
          onInstallPWA={async () => {
            if (!installPrompt) return;
            await installPrompt.prompt();
            const choice = await installPrompt.userChoice;
            if (choice.outcome === 'accepted') {
              setInstallPrompt(null);
            }
          }}
          onToggleTheme={() => setTheme((t) => (t === 'light' ? 'dark' : 'light'))}
          onClose={() => {
            setShowSettings(false);
            setSettingsPromptReason(undefined);
          }}
          onDependenciesChanged={() => void refreshData()}
        />
      )}
    </div>
  );
}

export default App;
