import { atom, read, update } from 'claude-code'
import type { EngineInterface, Register } from 'claude-code'

import type { Asking, Button, Choice, Hint, Reported, State } from '../types'

type DeviceInfo = {
  connected: boolean
  battery?: number
  charging?: boolean
  /** Why the daemon could not open the pad. */
  problem?: string
}

/** What the daemon sends this session, one JSON object per line. */
/** Where the daemon listens: a Unix socket, or on Windows a loopback URL and its secret. */
type Endpoint = { socket: string } | { url: string; token: string }

type Message =
  | ({ type: 'attached'; session: string } & Endpoint)
  | { type: 'status'; slot: number | null; device: DeviceInfo; waiting: number }
  | { type: 'state'; state: State }
  | ({ type: 'action' } & Action)
  | { type: 'notice'; text: string }
  | { type: 'error'; message: string }

/** A control on the pad, carried out through Claude Code. */
type Action =
  | { action: 'command'; command: string; args: string }
  | { action: 'text'; text: string; submit: boolean }
  | { action: 'submit' | 'interrupt' | 'fork' | 'archive' | 'effort-up' | 'effort-down' }
  /** A key of the row pressed while it answers a question: its option, A as 0. */
  | { action: 'pick'; option: number }

const EFFORTS = ['low', 'medium', 'high', 'xhigh', 'max']
const DEFAULT_EFFORT = 'high'
const LOW_BATTERY = 15
/** The Claude app's MCP server for its sessions: archiving one, among others. */
const APP_SESSIONS = 'ccd_session_mgmt'
/**
 * How long background work that has ended waits for the turn its
 * notification usually starts, before the key shows the work is over.
 */
const TURN_GRACE_MS = 3000
/** The Claude app's tool that draws the next-step box as a turn ends. */
const NEXT_STEP = 'mcp__ccd_turn__wrap_up'
/**
 * The next-step box's own action buttons, which the pad can't press, asked
 * for in words instead. Archive is done as the archive key does it.
 */
const APP_ACTIONS: Record<string, string> = {
  commit: 'Commit it',
  create_pr: 'Open a pull request',
  merge: 'Merge the pull request',
  fix_ci: 'Fix the failing CI',
  address_comments: 'Address the review comments',
  resolve_conflicts: 'Resolve the merge conflicts',
  verify: 'Verify it',
}

const session: {
  isActive: boolean
  hasReported: boolean
  state: State
  turnId: string | undefined
  effort: string | undefined
  /** The ids of the background work in flight: as this turn's Stop listed it, less what has ended since. */
  tasks: string[]
  /** An answer waits, unread, behind the background work. */
  answered: boolean
  /** The question this turn's next-step box asks; once the turn is over, the one ✓ and ✗ answer. */
  choice: Choice | undefined
  /** Where the daemon takes this session's state, once attached. */
  daemon: { session: string; endpoint: Endpoint } | undefined
  /** The pad problem last shown, so each is shown once. */
  problem: string | undefined
  sent: Promise<unknown>
} = {
  isActive: false,
  hasReported: false,
  state: 'idle',
  turnId: undefined,
  effort: undefined,
  tasks: [],
  answered: false,
  choice: undefined,
  daemon: undefined,
  problem: undefined,
  sent: Promise.resolve(),
}

const hint = atom({ plugin: 'codex-micro', key: 'hint' } as const, null as Hint)
const reported = atom({ plugin: 'codex-micro', key: 'reported' } as const, null as Reported | null)
const asking = atom({ plugin: 'codex-micro', key: 'asking' } as const, null as Asking)

/** The most options the agent keys answer: the pad's row of four, A to D. */
const MOST_OPTIONS = 4

/** A choice question of an AskUserQuestion call, as far as the keys answer it. */
type Question = { question: string; header: string; labels: string[]; isMulti: boolean }

/** A question dialog the agent keys are answering, and where it stands. */
type Answering = {
  questions: Question[]
  /** The question at hand. */
  index: number
  ticked: Set<number>
  /** Question text to the label picked, labels comma-joined for a multi-select. */
  answers: Record<string, string>
  /** Wakes the wait for a key, with its option. */
  pick: ((option: number) => void) | undefined
}

/** The question dialog this session's agent keys answer, while one is up. */
let answering: Answering | undefined

let windowsProgram: Promise<string> | undefined

/**
 * The program's path. On Windows the launcher can't hand its process over,
 * so it is asked for the path, fetching the program first if need be.
 */
function program($: EngineInterface): Promise<string> {
  const root = $.plugin.root
  if (!/^[A-Za-z]:[\\/]/.test(root)) {
    return Promise.resolve(`${root}/bin/codex-micro`)
  }
  const launcher = `${root}\\bin\\codex-micro.ps1`
  windowsProgram ??= $.process
    .run(['powershell.exe', '-NoProfile', '-ExecutionPolicy', 'Bypass', '-File', launcher, 'path'], {
      timeoutMs: 120000,
    })
    .then(({ exitCode, stdout, stderr }) => {
      if (exitCode !== 0) {
        throw new Error(stderr.trim())
      }
      return stdout.trim()
    })
  windowsProgram.catch(() => (windowsProgram = undefined))
  return windowsProgram
}

function show($: EngineInterface, line: Hint) {
  // Rejected once the module has unloaded, when there is nothing to draw.
  update($, hint, () => line).catch(() => undefined)
}

function remember($: EngineInterface) {
  const value: Reported = {
    state: session.state,
    turnId: session.turnId ?? null,
    effort: session.effort ?? null,
    tasks: session.tasks,
    answered: session.answered,
    choice: session.choice ?? null,
  }
  update($, reported, () => value).catch(() => undefined)
}

/** Tell the daemon this session's state. In order, and never awaited by a turn. */
function report($: EngineInterface, state: State, force = false) {
  if (!session.isActive || (session.state === state && !force)) {
    return
  }
  session.state = state
  session.hasReported = true
  remember($)
  const daemon = session.daemon
  if (daemon === undefined) {
    return // sent on attaching
  }
  session.sent = session.sent.then(async () => {
    // The id goes along each time: /clear changes it.
    // Unloaded meanwhile, the id is gone: the state still goes.
    const id = await $.session.id().catch(() => undefined)
    const body = JSON.stringify({ state, claude_session: id })
    await call($, daemon, 'state', body).catch(() => undefined)
  })
}

/** POSTs to one of this session's endpoints on the daemon. */
function call($: EngineInterface, daemon: { session: string; endpoint: Endpoint }, what: string, body: string) {
  const path = `/sessions/${daemon.session}/${what}`
  const e = daemon.endpoint
  return 'socket' in e
    ? $.http.fetch(`http://codex-micro${path}`, { method: 'POST', body, socketPath: e.socket })
    : $.http.fetch(`${e.url}${path}`, { method: 'POST', body, headers: { authorization: `Bearer ${e.token}` } })
}

/**
 * The ids of the background work a Stop lists in flight: commands, Monitors,
 * subagents, workflows. A scheduled cron (`session_crons`) does nothing until
 * it fires, so it doesn't count.
 */
function inFlight(e: unknown): string[] {
  const tasks = (e as { background_tasks?: unknown } | null)?.background_tasks
  return Array.isArray(tasks)
    ? tasks.map(t => (t as { id?: unknown } | null)?.id).filter((id): id is string => typeof id === 'string')
    : []
}

/**
 * The ids of the background work a task notification says has ended: one with
 * a `<status>`, which a Monitor's events lack.
 */
function endedTasks(text: string): string[] {
  if (!text.trimStart().startsWith('<task-notification>') || !text.includes('<status>')) {
    return []
  }
  return [...text.matchAll(/<task-id>([^<]+)<\/task-id>/g)].map(m => m[1] ?? '')
}

/**
 * Keeps the background work in flight. Once none is left while the key shows
 * it, the key shows how the turn before it ended: unread or idle. Work that
 * ends usually starts a turn at once with its notification, so that waits a
 * moment, and gives way to a turn that starts.
 */
async function track($: EngineInterface, tasks: string[]) {
  session.tasks = tasks
  remember($)
  if (session.state !== 'background' || tasks.length > 0) {
    return
  }
  await $.clock.sleep(TURN_GRACE_MS)
  if (session.state === 'background' && session.tasks.length === 0) {
    const answered = session.answered
    session.answered = false
    report($, answered ? 'unread' : 'idle')
  }
}

/**
 * Waits for the pad to answer a permission prompt. The dialog stays up and
 * answers from the keyboard meanwhile; the daemon stops waiting then. A
 * dropped connection (the daemon restarting) asks again.
 */
async function askPad($: EngineInterface): Promise<'allow' | 'deny' | null> {
  // After the state, so the prompt is not taken for one already answered.
  await session.sent
  while (session.state === 'awaiting') {
    const daemon = session.daemon
    const reply = daemon === undefined ? undefined : await call($, daemon, 'ask', '').catch(() => undefined)
    if (reply?.ok) {
      return (JSON.parse(reply.text) as { answer: 'allow' | 'deny' | null }).answer ?? null
    }
    await $.clock.sleep(1000)
  }
  return null
}

/**
 * The questions of an AskUserQuestion call when the agent keys can answer every
 * one, else null (a free-text or number question is left to the dialog).
 */
function choiceQuestions(input: unknown): Question[] | null {
  const asked = (input as { questions?: unknown } | null)?.questions
  if (!Array.isArray(asked) || asked.length === 0) {
    return null
  }
  const questions: Question[] = []
  for (const q of asked) {
    const { question, header, options, multiSelect } = (q ?? {}) as Record<string, unknown>
    const labels = Array.isArray(options) ? options.map(o => (o as { label?: unknown } | null)?.label) : []
    const isChoice = labels.length > 0 && labels.length <= MOST_OPTIONS && labels.every(l => typeof l === 'string')
    if (typeof question !== 'string' || !isChoice) {
      return null
    }
    questions.push({
      question,
      header: typeof header === 'string' ? header : '',
      labels: labels as string[],
      isMulti: multiSelect === true,
    })
  }
  return questions
}

/** Who asks, in words: "[1/2] Library". */
function asker(at: NonNullable<Asking>) {
  return [at.step === '' ? '' : `[${at.step}]`, at.header].filter(s => s !== '').join(' ')
}

/** Which keys do what, in words: the row's lit keys, named as the dialog names its options. */
function keysHelp(at: NonNullable<Asking>) {
  const last = String.fromCharCode(65 + at.count - 1)
  const keys = at.count === 1 ? 'A' : `A–${last}`
  return at.isMulti ? `lit keys (${keys}) tick, ✓ answers` : `press a lit key (${keys}) to answer`
}

/**
 * Shows the question the agent keys answer: its options lit on the pad (the
 * desktop app draws its dialog once, and a line above it never again), and
 * in a line above the dialog. A toast says which keys as a question comes up
 * (`isNew`). Nothing once it is answered.
 */
function drawQuestion($: EngineInterface, isNew = false) {
  const p = answering
  const q = p?.questions[p.index]
  let value: Asking = null
  if (p !== undefined && q !== undefined) {
    const ticked = [...p.ticked].sort((a, b) => a - b)
    value = {
      step: p.questions.length > 1 ? `${p.index + 1}/${p.questions.length}` : '',
      header: q.header,
      count: q.labels.length,
      isMulti: q.isMulti,
      ticked: ticked.map(i => q.labels[i] ?? ''),
    }
    if (isNew) {
      $.ui.toast(`🎛 ${asker(value)}: ${keysHelp(value)}`)
    }
  }
  update($, asking, () => value).catch(() => undefined)
  const lit =
    p !== undefined && q !== undefined
      ? { count: q.labels.length, ticked: [...p.ticked].sort((a, b) => a - b) }
      : { count: 0 }
  const daemon = session.daemon
  if (daemon !== undefined) {
    // In order, after the state.
    session.sent = session.sent
      .catch(() => undefined)
      .then(() => call($, daemon, 'question', JSON.stringify(lit)).catch(() => undefined))
  }
}

/**
 * Takes a key on the question at hand: an option's key picks it, or on a
 * multi-select ticks it; there the check key (`option` undefined) answers
 * with what is ticked. The check key waits for a pick on a single choice.
 * True once every question is answered.
 */
function take(p: Answering, option: number | undefined): boolean {
  const q = p.questions[p.index]
  if (q === undefined) {
    return true
  }
  let picked: number[]
  if (option !== undefined && option < q.labels.length) {
    if (q.isMulti) {
      if (!p.ticked.delete(option)) {
        p.ticked.add(option)
      }
      return false
    }
    picked = [option]
  } else {
    if (!q.isMulti || p.ticked.size === 0) {
      return false
    }
    picked = [...p.ticked].sort((a, b) => a - b)
  }
  p.answers[q.question] = picked.map(i => q.labels[i]).join(', ')
  p.index++
  p.ticked = new Set()
  return p.index >= p.questions.length
}

/**
 * Answers a question dialog from the pad: each option lit on the row of four
 * agent keys, A first, pressed to pick it; the check key answers a
 * multi-select, the cross dismisses. The dialog stays up and answers from the keyboard meanwhile, as
 * a permission prompt does. Resolves to the answers, 'deny', or null once the
 * dialog was answered on screen.
 */
async function answerFromPad($: EngineInterface, questions: Question[]): Promise<Record<string, string> | 'deny' | null> {
  const p: Answering = { questions, index: 0, ticked: new Set(), answers: {}, pick: undefined }
  answering = p
  drawQuestion($, true)
  try {
    let keys = askPad($)
    for (;;) {
      const pressed = new Promise<{ option: number }>(resolve => (p.pick = option => resolve({ option })))
      const got = await Promise.race([keys, pressed])
      if (got === null || got === 'deny') {
        return got
      }
      const at = p.index
      const option = got === 'allow' ? undefined : got.option
      if (take(p, option)) {
        return p.answers
      }
      if (got === 'allow') {
        keys = askPad($)
      }
      if (option !== undefined || p.index !== at) {
        drawQuestion($, p.index !== at)
      }
    }
  } finally {
    if (answering === p) {
      answering = undefined
    }
    drawQuestion($)
  }
}

/** The text of a tool's result, however its blocks are nested. */
function textOf(value: unknown): string {
  if (typeof value === 'string') {
    return value
  }
  if (Array.isArray(value)) {
    return value.map(textOf).join('')
  }
  if (value !== null && typeof value === 'object') {
    const { text, content } = value as { text?: unknown; content?: unknown }
    return typeof text === 'string' ? text : textOf(content)
  }
  return ''
}

/**
 * The question a next-step call puts to you, with its buttons, or null when
 * it asks none (a recap alone draws no buttons).
 */
function choiceOf(input: unknown): Choice | null {
  const { ask, actions } = (input ?? {}) as Record<string, unknown>
  let listed = actions
  if (typeof listed === 'string') {
    try {
      listed = JSON.parse(listed)
    } catch {
      return null
    }
  }
  if (typeof ask !== 'string' || ask.trim() === '' || !Array.isArray(listed)) {
    return null
  }
  const buttons = listed.flatMap((a): Button[] => {
    const { label, action } = (a ?? {}) as Record<string, unknown>
    const named = typeof label === 'string' && label.trim() !== '' ? label : undefined
    if (typeof action === 'string' && action !== '') {
      return [{ label: named ?? action, action }]
    }
    return named === undefined ? [] : [{ label: named }]
  })
  return buttons.length === 0 ? null : { ask, buttons }
}

/** Which keys press which button, in words. */
function choiceHelp(choice: Choice) {
  const [first, second] = choice.buttons
  return `✓ ${first?.label ?? ''} · ✗ ${second?.label ?? 'not now'}`
}

/**
 * Presses a button of the next-step box from the pad: a reply goes as your
 * answer, the way the button sends it; one of the app's actions is asked
 * for in words. False for an action the pad can't stand in for.
 */
async function pressButton($: EngineInterface, button: Button): Promise<boolean> {
  if (button.action === 'archive') {
    await act($, { action: 'archive' })
    return true
  }
  const text = button.action === undefined ? button.label : APP_ACTIONS[button.action]
  if (text === undefined) {
    return false
  }
  void $.prompt.submit({ text, asUser: true }).catch(() => undefined)
  return true
}

/**
 * Waits for ✓ or ✗ on the next-step box's question while the key shows it
 * waits on you: ✓ presses its first button, ✗ its second, or with one alone
 * puts the question by. The box answers in the app meanwhile, which starts a
 * turn and so ends the wait.
 */
async function decide($: EngineInterface, choice: Choice, isNew = true) {
  if (isNew) {
    $.ui.toast(`🎛 ${choiceHelp(choice)}`)
  }
  for (;;) {
    const answer = await askPad($).catch(() => null)
    if (answer === null || session.choice !== choice) {
      return
    }
    const button = choice.buttons[answer === 'allow' ? 0 : 1]
    if (button === undefined) {
      // Put by, as read.
      session.choice = undefined
      session.answered = false
      report($, session.tasks.length > 0 ? 'background' : 'idle')
      return
    }
    session.choice = undefined
    remember($)
    if (await pressButton($, button)) {
      return
    }
    session.choice = choice
    remember($)
    $.ui.toast(`Codex Micro: press "${button.label}" in the Claude app`)
  }
}

/** On (re)connecting: send the state again, or after a reload, the one before it. */
async function resync($: EngineInterface) {
  if (session.hasReported) {
    report($, session.state, true)
    return
  }
  const before = await read($, reported).catch(() => null)
  if (before !== null && !session.hasReported) {
    session.turnId = before.turnId ?? undefined
    session.effort = before.effort ?? undefined
    session.tasks = before.tasks ?? []
    session.answered = before.answered ?? false
    session.choice = before.state === 'awaiting' ? (before.choice ?? undefined) : undefined
    // Its background work ended as the plugin reloaded: how the turn before it ended.
    const isOver = before.state === 'background' && session.tasks.length === 0
    report($, isOver ? (session.answered ? 'unread' : 'idle') : before.state, true)
    if (session.choice !== undefined) {
      // Still on the next-step box's question: ✓ and ✗ answer it again.
      void decide($, session.choice, false).catch(() => undefined)
    }
  }
}

function statusLine(m: { slot: number | null; device: DeviceInfo; waiting: number }) {
  if (!m.device.connected) {
    return m.device.problem === undefined ? 'pad asleep' : 'pad unavailable: run /codex-micro'
  }
  const parts = [m.slot === null ? 'no free key' : `key ${m.slot + 1}`]
  const { battery, charging } = m.device
  if (battery !== undefined) {
    parts.push(`${charging ? '⚡' : battery <= LOW_BATTERY ? '🪫' : '🔋'}${battery}%`)
  }
  if (m.waiting > 0) {
    parts.push(`${m.waiting} waiting`)
  }
  return parts.join(' · ')
}

function stepEffort(current: string | undefined, step: number) {
  const at = EFFORTS.indexOf(current ?? DEFAULT_EFFORT)
  const from = at === -1 ? EFFORTS.indexOf(DEFAULT_EFFORT) : at
  return EFFORTS[Math.min(EFFORTS.length - 1, Math.max(0, from + step))] ?? DEFAULT_EFFORT
}

async function act($: EngineInterface, m: Action) {
  switch (m.action) {
    case 'pick':
      answering?.pick?.(m.option)
      return
    case 'command':
      await $.command.run({ command: m.command, args: m.args })
      return
    case 'text':
      if (m.submit) {
        void $.prompt.submit({ text: m.text })
      } else {
        await $.prompt.fill({ text: m.text, mode: 'insert' })
      }
      return
    case 'submit': {
      const { text } = await $.prompt.read()
      if (text.trim() !== '') {
        await $.prompt.fill({ text: '', mode: 'replace' })
        void $.prompt.submit({ text })
      }
      return
    }
    case 'interrupt':
      if (session.turnId !== undefined) {
        await $.turn.abort({ turnId: session.turnId })
      }
      return
    case 'effort-up':
    case 'effort-down': {
      const level = stepEffort(session.effort, m.action === 'effort-up' ? 1 : -1)
      session.effort = level
      remember($)
      await $.command.run({ command: 'effort', args: level })
      $.ui.toast(`Effort: ${level}`)
      return
    }
    case 'fork': {
      // A copy of the conversation in a terminal of its own, so it gets a key.
      const id = await $.session.id()
      const cwd = await $.session.cwd()
      await $.process.run([await program($), 'launch', cwd, 'claude', '--resume', id, '--fork-session'])
      $.ui.toast('Forked into a new terminal')
      return
    }
    case 'archive': {
      // The Claude app archives it, by its own rules: it may ask first, and
      // it says why when it won't (a turn still running, say).
      const result = await $.mcp
        .call(APP_SESSIONS, 'archive_session', { session_id: 'self', reason: 'Archived from the Codex Micro' })
        .catch(() => null)
      if (result === null) {
        $.ui.toast('Codex Micro: only a session the Claude app runs can be archived')
        return
      }
      const said = result.content.map(block => block.text ?? '').join(' ').trim()
      if (result.isError || said !== '') {
        $.ui.toast(`Codex Micro: ${said || 'not archived'}`)
      }
      return
    }
  }
}

async function receive($: EngineInterface, m: Message) {
  switch (m.type) {
    case 'attached': {
      const { type: _, session: id, ...endpoint } = m
      session.daemon = { session: id, endpoint }
      await resync($)
      return
    }
    case 'status':
      show($, statusLine(m))
      if (m.device.problem !== undefined && m.device.problem !== session.problem) {
        $.ui.toast(`Codex Micro: ${m.device.problem}`)
      }
      session.problem = m.device.problem
      return
    case 'state':
      // The daemon moved this session itself: its answer was read on screen.
      session.state = m.state
      remember($)
      return
    case 'action':
      await act($, m)
      return
    case 'notice':
      $.ui.toast(m.text)
      return
    case 'error':
      $.ui.log(`codex-micro: ${m.message}`, { to: 'debug' })
      return
  }
}

/** Gives the session a key, for as long as it lives. */
function start($: EngineInterface) {
  if (!session.isActive) {
    session.isActive = true
    // Ending the loop (session exit, plugin reload) ends attach, which frees the key.
    void follow($)
  }
}

/** Runs the session's attach process and handles what it relays, for the session's life. */
async function follow($: EngineInterface) {
  let buffered = ''
  let failure = ''
  let argv: string[]
  try {
    argv = [await program($), 'attach']
  } catch (e) {
    $.ui.toast(String(e instanceof Error ? e.message : e))
    return
  }
  const attach = $.process.spawn({ argv, env: { CODEX_MICRO_CLAUDE_SESSION: await $.session.id() } })
  for await (const { stream, text } of attach) {
    if (stream === 'stderr') {
      $.ui.log(`codex-micro: ${text}`, { to: 'debug' })
      failure += text
      continue
    }
    buffered += text
    const lines = buffered.split('\n')
    buffered = lines.pop() ?? ''
    for (const line of lines) {
      try {
        await receive($, JSON.parse(line) as Message)
      } catch (e) {
        $.ui.log(`codex-micro: ${line}: ${e}`, { to: 'debug' })
      }
    }
  }
  session.daemon = undefined
  show($, null)
  if (failure.trim() !== '') {
    // attach stopped for good: the download failed, or the plugin needs a restart.
    $.ui.toast(failure.trim().split('\n').pop() ?? failure)
  }
}

export const register: Register = on => {
  on('session.start', async ($, e, next) => {
    const started = await next(e)
    $.command
      .register({ name: 'codex-micro', description: 'Check the Codex Micro setup and show its status' })
      .catch(() => undefined)
    // A reload runs this again, but no client attaches again: a session the
    // desktop app or a phone already draws keeps its key by the roster.
    if (e.isInteractive || (await $.session.surfaces()).length > 0) {
      start($)
    }
    return started
  })

  // The desktop app runs sessions through the SDK, which start without a
  // person at them: one is there once a client attaches to draw. Any surface
  // counts, so a phone on Remote Control (`mobile`) takes a key as the desktop
  // app does.
  on('session.attach', async ($, e, next) => {
    const attached = await next(e)
    start($)
    return attached
  })

  // A Remote Control prompt (origin `bridge`) means a person is driving this
  // session from another device, even one that never attached to draw.
  on('session.receive', ($, e, next) => {
    if (e.origin.kind === 'bridge' && e.agentId === undefined) {
      start($)
    }
    return next(e)
  }).catch(($, e, next) => next(e))

  on('command.run', { command: 'codex-micro' }, async $ => {
    const { stdout, stderr } = await $.process.run([await program($), 'doctor'], { timeoutMs: 120000 })
    return { text: (stdout || stderr).trimEnd() }
  })

  on('turn.start', ($, e, next) => {
    if (e.agentId === undefined) {
      session.turnId = e.turnId
      // Its Stop lists the background work again, whichever turn started it.
      session.tasks = []
      session.answered = false
      session.choice = undefined
      report($, 'working')
    }
    return next(e)
  })

  // The pad's check and cross answer the prompt here, in any terminal or app.
  on('classic.PermissionRequest', async ($, e, next) => {
    report($, 'awaiting')
    // A question dialog is a permission prompt too: the agent keys pick its
    // answers, handed back as the tool's `answers`, the way an SDK host does.
    if (e.tool_name === 'AskUserQuestion') {
      const questions = choiceQuestions(e.tool_input)
      const picked = questions === null ? null : await answerFromPad($, questions).catch(() => null)
      if (picked === 'deny') {
        return { decision: { behavior: 'deny', message: 'Dismissed from the Codex Micro', interrupt: true } }
      }
      if (picked !== null) {
        report($, 'working')
        const input = (e.tool_input ?? {}) as Record<string, unknown>
        return { decision: { behavior: 'allow', updatedInput: { ...input, answers: picked } } }
      }
      return next(e)
    }
    const answer = await askPad($).catch(() => null)
    if (answer === 'allow') {
      report($, 'working')
      return { decision: { behavior: 'allow' } }
    }
    if (answer === 'deny') {
      return { decision: { behavior: 'deny', message: 'Denied from the Codex Micro', interrupt: true } }
    }
    return next(e)
  }).catch(($, e, next) => next(e))

  // A tool call resolves once its permission prompt is answered.
  on('tool.call', async ($, e, next) => {
    const result = await next(e)
    if (session.state === 'awaiting') {
      report($, 'working')
    }
    return result
  }).catch(($, e, next) => next(e))

  // The question the Claude app's next-step box will ask as the turn ends,
  // when the app shows it (it drops one whose button it can't draw).
  on('tool.call', { tool: NEXT_STEP }, async ($, e, next) => {
    const result = await next(e)
    if (e.agentId === undefined) {
      const isShown = result.deny === undefined && result.isError !== true && !/^\s*Not shown\b/.test(textOf(result.result))
      session.choice = isShown ? (choiceOf(e) ?? undefined) : undefined
    }
    return result
  }).catch(($, e, next) => next(e))

  on('turn.complete', ($, e, next) => {
    if (e.agentId === undefined) {
      session.turnId = undefined
      const choice = e.reason === 'answer' ? session.choice : undefined
      session.choice = choice
      if (choice !== undefined) {
        // The turn ends on a question in the next-step box: it waits on you,
        // and ✓ or ✗ answers it.
        session.answered = session.tasks.length > 0
        report($, 'awaiting')
        void decide($, choice).catch(() => undefined)
      } else if (e.reason === 'answer' && session.tasks.length > 0) {
        // Still busy, in the background: its answer waits behind it.
        session.answered = true
        report($, 'background')
      } else {
        // An interrupted turn runs no Stop, so the work it leaves is not known.
        report($, e.reason === 'answer' ? 'unread' : e.reason === 'aborted' ? 'idle' : 'error')
      }
    }
    return next(e)
  })

  // The effort each turn ran at, so the dial steps from the current level.
  // And the background work in flight as the turn ends, ahead of turn.complete.
  on('classic.Stop', ($, e, next) => {
    const level = (e as { effort?: { level?: string } }).effort?.level
    if (level !== undefined) {
      session.effort = level
    }
    void track($, inFlight(e)).catch(() => undefined)
    return next(e)
  }).catch(($, e, next) => next(e))

  // A subagent's Stop lists the session's background work too, itself aside.
  on('classic.SubagentStop', ($, e, next) => {
    void track($, inFlight(e).filter(id => id !== e.agent_id)).catch(() => undefined)
    return next(e)
  }).catch(($, e, next) => next(e))

  // Background work that ends queues its notification, whether or not a turn
  // follows (one stopped from the tasks list starts none).
  on('session.append', { door: 'queue' }, ($, e, next) => {
    const ended = endedTasks(e.message.content.map(block => (typeof block.text === 'string' ? block.text : '')).join(''))
    if (ended.some(id => session.tasks.includes(id))) {
      void track($, session.tasks.filter(id => !ended.includes(id))).catch(() => undefined)
    }
    return next(e)
  }).catch(($, e, next) => next(e))

  // Typing in the prompt box means the last answer has been read.
  on('prompt.edit', ($, e, next) => {
    if (session.state === 'unread' || session.state === 'error') {
      report($, 'idle')
    } else if (session.state === 'background' && session.answered) {
      session.answered = false
      remember($)
    }
    return next(e)
  })

  // Above a question dialog the agent keys answer: which keys do what.
  on('ui.render', { component: 'AskUserQuestion' }, async ($, e, next) => {
    const at = await read($, asking)
    if (at === null) {
      return next(e)
    }
    const node = await next(e)
    const { Box, Text } = $.ui.resolve(e)
    const rows = [
      Text({
        children: [
          Text({ dimColor: true, children: `Codex Micro ${asker(at)}: ` }),
          Text({ bold: true, children: keysHelp(at) }),
        ],
      }),
    ]
    if (at.isMulti && at.ticked.length > 0) {
      rows.push(Text({ dimColor: true, children: `Ticked: ${at.ticked.join(', ')}` }))
    }
    rows.push(Text({ dimColor: true, children: '✗ dismisses' }))
    return Box({ flexDirection: 'column', children: [...rows, node] })
  })

  on('ui.render', { component: 'PromptHint' }, async ($, e, next) => {
    const line = await read($, hint)
    return line === null ? next(e) : next({ ...e, props: { ...e.props, tail: line } })
  })
}
