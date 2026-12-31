// Access to the Wails-generated bindings.
//
// Wails writes frontend/wailsjs/go/api/API.js at build time. That directory is a
// build artefact and is gitignored, so importing it directly would break both
// `npm run typecheck` on a clean checkout and any future browser-based test
// harness. Reading the methods off `window.go` at call time, the same object
// the generated module wraps, keeps the source tree self-contained.

import type {
  ChatReply,
  Dashboard,
  Diff,
  Edit,
  Fleet,
  HyctlStatus,
  InstallResult,
  KeyTest,
  MCPPanel,
  MCPSyncProgress,
  MCPSyncResult,
  HeadPanel,
  ModelRegistry,
  ProviderKeys,
  ReviewOutcome,
  QuestionQueue,
  SecurityReport,
  Settings,
  Session,
  UpdateStatus,
  UpgradeResult,
  Version,
} from './types'
import { CHAT_STREAM_EVENT, type ChatStreamEvent } from './chatStream'

interface WailsGo {
  api: {
    API: {
      GetDashboard(): Promise<Dashboard>
      GetFleet(): Promise<Fleet>
      GetSession(runID: string): Promise<Session>
      GetEdits(runID: string): Promise<Edit[]>
      Chat(prompt: string, enumKey: string, runID: string, tier: string, head: string): Promise<ChatReply>
      ApproveEdit(file: string): Promise<ReviewOutcome>
      RejectEdit(file: string): Promise<ReviewOutcome>
      GetMCPServers(): Promise<MCPPanel>
      SyncMCPRegistry(): Promise<MCPSyncResult>
      GetHeads(): Promise<HeadPanel>
      GetPendingQuestions(): Promise<QuestionQueue>
      AnswerQuestion(taskID: string, answer: string): Promise<ChatReply>
      DeclineQuestion(taskID: string, reason: string): Promise<void>
      ChatEnums(): Promise<string[]>
      NewRunID(): Promise<string>
      GetDiff(runID: string, ref: string, file: string): Promise<Diff>
      GetVersion(): Promise<Version>
      GetUpdateStatus(): Promise<UpdateStatus>
      TriggerUpgrade(): Promise<UpgradeResult>
      CheckHyctl(): Promise<HyctlStatus>
      InstallHyctl(): Promise<InstallResult>
      GetSecurity(): Promise<SecurityReport>
      GetModels(): Promise<ModelRegistry>
      GetSettings(): Promise<Settings>
      SaveSettings(s: Settings): Promise<Settings>
      SaveTheme(mode: string): Promise<void>
      GetProviderKeys(): Promise<ProviderKeys>
      SaveProviderKey(provider: string, key: string): Promise<ProviderKeys>
      RemoveProviderKey(provider: string): Promise<ProviderKeys>
      TestProviderKey(provider: string): Promise<KeyTest>
    }
  }
}

declare global {
  interface Window {
    go?: WailsGo
    runtime?: {
      EventsOn(name: string, cb: (...data: unknown[]) => void): () => void
      WindowSetBackgroundColour?(r: number, g: number, b: number, a: number): void
      BrowserOpenURL?(url: string): void
    }
  }
}

/**
 * Subscribe to a dispatch's stream events, returning the unsubscribe.
 *
 * Read off `window.runtime` at call time for the same reason the methods are:
 * the generated module is a gitignored build artefact. A missing runtime is not
 * an error here, unlike a missing backend, `vite` alone renders a chat that
 * cannot stream, which is the pre-#799 behaviour and not a broken window.
 */
export function onChatStream(cb: (ev: ChatStreamEvent) => void): () => void {
  const rt = window.runtime
  if (!rt?.EventsOn) return () => {}
  return rt.EventsOn(CHAT_STREAM_EVENT, (...data: unknown[]) => cb(data[0] as ChatStreamEvent))
}

/** Must match api.MCPSyncProgressEvent. */
export const MCP_SYNC_PROGRESS_EVENT = 'mcp:sync-progress'

/** Subscribe to registry sync progress, returning the unsubscribe. */
export function onMCPSyncProgress(cb: (p: MCPSyncProgress) => void): () => void {
  const rt = window.runtime
  if (!rt?.EventsOn) return () => {}
  return rt.EventsOn(MCP_SYNC_PROGRESS_EVENT, (...data: unknown[]) => cb(data[0] as MCPSyncProgress))
}

function backend() {
  const go = window.go
  if (!go?.api?.API) {
    throw new Error('Wails backend not available, run `wails dev` rather than `vite` alone')
  }
  return go.api.API
}

export const GetDashboard = (): Promise<Dashboard> => backend().GetDashboard()
export const GetFleet = (): Promise<Fleet> => backend().GetFleet()
export const GetSession = (runID: string): Promise<Session> => backend().GetSession(runID)
export const GetEdits = (runID: string): Promise<Edit[]> => backend().GetEdits(runID)
export const GetDiff = (runID: string, ref: string, file: string): Promise<Diff> =>
  backend().GetDiff(runID, ref, file)
export const Chat = (
  prompt: string,
  enumKey: string,
  runID: string,
  tier: string,
  head: string,
): Promise<ChatReply> => backend().Chat(prompt, enumKey, runID, tier, head)

export const ApproveEdit = (file: string): Promise<ReviewOutcome> => backend().ApproveEdit(file)

export const RejectEdit = (file: string): Promise<ReviewOutcome> => backend().RejectEdit(file)

export const GetMCPServers = (): Promise<MCPPanel> => backend().GetMCPServers()

export const SyncMCPRegistry = (): Promise<MCPSyncResult> => backend().SyncMCPRegistry()
export const GetHeads = (): Promise<HeadPanel> => backend().GetHeads()

export const GetPendingQuestions = (): Promise<QuestionQueue> => backend().GetPendingQuestions()

export const AnswerQuestion = (taskID: string, answer: string): Promise<ChatReply> =>
  backend().AnswerQuestion(taskID, answer)

export const DeclineQuestion = (taskID: string, reason: string): Promise<void> =>
  backend().DeclineQuestion(taskID, reason)
export const ChatEnums = (): Promise<string[]> => backend().ChatEnums()
export const NewRunID = (): Promise<string> => backend().NewRunID()
export const GetVersion = (): Promise<Version> => backend().GetVersion()
export const GetUpdateStatus = (): Promise<UpdateStatus> => backend().GetUpdateStatus()
export const TriggerUpgrade = (): Promise<UpgradeResult> => backend().TriggerUpgrade()
export const CheckHyctl = (): Promise<HyctlStatus> => backend().CheckHyctl()
export const InstallHyctl = (): Promise<InstallResult> => backend().InstallHyctl()
export const GetSecurity = (): Promise<SecurityReport> => backend().GetSecurity()
export const GetModels = (): Promise<ModelRegistry> => backend().GetModels()
export const GetSettings = (): Promise<Settings> => backend().GetSettings()
export const SaveSettings = (s: Settings): Promise<Settings> => backend().SaveSettings(s)
/** Records the theme so the native window opens in it next launch. No backend is
 *  not an error here: `vite` alone has no native window to paint. */
export const SaveTheme = (mode: string): Promise<void> =>
  window.go?.api?.API ? backend().SaveTheme(mode) : Promise.resolve()

export const GetProviderKeys = (): Promise<ProviderKeys> => backend().GetProviderKeys()
export const SaveProviderKey = (provider: string, key: string): Promise<ProviderKeys> =>
  backend().SaveProviderKey(provider, key)
export const RemoveProviderKey = (provider: string): Promise<ProviderKeys> =>
  backend().RemoveProviderKey(provider)
export const TestProviderKey = (provider: string): Promise<KeyTest> =>
  backend().TestProviderKey(provider)

/**
 * Opens a page in the person's browser. A plain link would navigate the app's
 * own webview away from Hydra, with no back button to return.
 */
export function openExternal(url: string): void {
  const open = window.runtime?.BrowserOpenURL
  if (open) open(url)
  else window.open(url, '_blank', 'noopener')
}
