/**
 * A session's state, as the pad shows it. `background`: its turn is over,
 * and background work it started still runs.
 */
export type State = 'idle' | 'working' | 'background' | 'awaiting' | 'unread' | 'error'

/** The line shown at the end of the prompt hint, or null for none. */
export type Hint = string | null

/**
 * A button of the Claude app's next-step box: a reply, sent as your answer,
 * or one of the app's own actions (`commit`, `create_pr`, ...).
 */
export type Button = { label: string; action?: string }

/**
 * The question the Claude app's next-step box asks as a turn ends, and its
 * buttons, the one it recommends first: ✓ presses the first, ✗ the second.
 */
export type Choice = { ask: string; buttons: Button[] }

/**
 * What a session last reported, kept across reloads of the plugin; and while
 * it works in the background, the ids of that work and whether an answer
 * waits behind it; and the next-step question it waits on, if any.
 */
export type Reported = {
  state: State
  turnId: string | null
  effort: string | null
  tasks?: string[]
  answered?: boolean
  choice?: Choice | null
}

/**
 * The question the pad's agent keys answer, drawn above its dialog, or null
 * when they answer none.
 */
export type Asking = {
  /** Which question of several, "1/2"; empty when there is one. */
  step: string
  header: string
  /** How many options: the first keys answer them. */
  count: number
  isMulti: boolean
  /** The labels ticked so far (multi-select). */
  ticked: string[]
} | null

declare module 'claude-code' {
  interface PluginState {
    'codex-micro': { hint: Hint; reported: Reported | null; asking: Asking }
  }
}
