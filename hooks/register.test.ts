import { expect, mock, test } from 'claude-code/testing'
import type { Engine } from 'claude-code/testing'
import type { On } from 'claude-code'

const STATUS = { type: 'status', slot: 2, device: { connected: true, battery: 61, charging: false }, waiting: 1 }

const ATTACHED = { type: 'attached', session: 's1', socket: '/run/codex-micro/daemon.sock' }

/** Lets the module's pending promises run. */
async function settle() {
  for (let i = 0; i < 1000; i++) {
    await Promise.resolve()
  }
}

/**
 * Stands in for the daemon: the attach process relays `messages` and then
 * whatever `relay` is given, one per line, until `detach`. Records each
 * state the plugin sends it.
 */
function fakeDaemon(on: On, messages: object[], answers: ('allow' | 'deny' | null | 'wait')[] = []) {
  const sent: string[] = []
  const lit: object[] = []
  const queue = [...messages]
  let wake = () => {}
  let release: (answer: 'allow' | 'deny' | null) => void = () => {}
  let isDetached = false
  on('http.fetch', async (_, e) => {
    expect(e.init?.socketPath).toBe(ATTACHED.socket)
    if (e.url === 'http://codex-micro/sessions/s1/ask') {
      let answer = answers.shift() ?? null
      if (answer === 'wait') {
        // Until ✓ or ✗ is pressed (`press`), or unanswered at detach.
        answer = await new Promise<'allow' | 'deny' | null>(resolve => (release = resolve))
      }
      return { value: { status: 200, ok: true, headers: {}, text: JSON.stringify({ answer }) } }
    }
    if (e.url === 'http://codex-micro/sessions/s1/question') {
      lit.push(JSON.parse(typeof e.init?.body === 'string' ? e.init.body : '{}') as object)
      return { value: { status: 204, ok: true, headers: {}, text: '' } }
    }
    expect(e.url).toBe('http://codex-micro/sessions/s1/state')
    sent.push((JSON.parse(e.init?.body ?? '{}') as { state: string }).state)
    return { value: { status: 204, ok: true, headers: {}, text: '' } }
  })
  on('process.spawn', async function* () {
    while (!isDetached) {
      const next = queue.shift()
      if (next === undefined) {
        await new Promise<void>(resolve => (wake = resolve))
        continue
      }
      yield { stream: 'stdout' as const, text: `${JSON.stringify(next)}\n` }
    }
    return { value: { code: 0, signal: null } }
  })
  on('session.start', (_, e) => ({ cwd: e.cwd }))
  on('session.id', () => ({ value: 'claude-session-1' }))
  return {
    sent,
    lit,
    /** Presses ✓ or ✗ for a waiting ask. */
    press: (answer: 'allow' | 'deny') => release(answer),
    relay: (m: object) => {
      queue.push(m)
      wake()
    },
    detach: () => {
      isDetached = true
      wake()
      release(null)
    },
  }
}

const START = { cwd: '/tmp/project', surface: 'terminal', isInteractive: true } as const

test('reports each phase of a turn, and shows the pad under the prompt', async ($, on) => {
  const daemon = fakeDaemon(on, [ATTACHED, STATUS])
  on('turn.start', () => ({ turnId: 't1' }))
  on('turn.complete', () => ({ text: 'done' }))
  on('classic.PermissionRequest', () => ({}))
  let tail: string | undefined
  on('ui.render', ($, e) => {
    tail = (e.props as { tail?: string }).tail
    const { Text } = $.ui.resolve(e)
    return h(Text, null, '? for shortcuts') as never
  })

  await $.session.start(START)
  await settle()
  await $.turn.start({ turnId: 't1' } as never)
  await $.classic.PermissionRequest({ tool_name: 'Bash', tool_input: { command: 'ls' } } as never)
  await $.turn.complete({ turnId: 't1', reason: 'answer', answer: 'done', durationMs: 1, isAborted: false } as never)
  await settle()
  expect(daemon.sent).toEqual(['working', 'awaiting', 'unread'])

  const props = { isDraft: false, isWorking: false, hint: '? for shortcuts' }
  await $.ui.mount({ plugin: 'codex-micro', surface: 'terminal', component: 'PromptHint', props } as never)
  expect(tail).toBe('key 3 · 🔋61% · 1 waiting')
  daemon.detach()
})

test('sends its state again when the daemon reconnects', async ($, on) => {
  const daemon = fakeDaemon(on, [ATTACHED, STATUS])
  on('turn.start', () => ({ turnId: 't1' }))

  await $.session.start(START)
  await $.turn.start({ turnId: 't1' } as never)
  await settle()
  daemon.relay(ATTACHED)
  await settle()
  expect(daemon.sent).toEqual(['working', 'working'])
  daemon.detach()
})

test('carries out what the pad asks of this session', async ($, on) => {
  const daemon = fakeDaemon(on, [
    ATTACHED,
    STATUS,
    { type: 'action', action: 'command', command: 'fast', args: '' },
    { type: 'action', action: 'effort-up' },
    { type: 'action', action: 'submit' },
  ])
  const commands: string[] = []
  const submitted: string[] = []
  on('command.run', (_, e) => {
    commands.push(`/${e.command} ${e.args}`.trim())
    return { text: '' }
  })
  on('prompt.read', () => ({ value: { text: 'fix the bug', cursor: 11 } }))
  on('prompt.fill', () => ({ isFilled: true }))
  on('prompt.submit', (_, e) => {
    submitted.push(e.text)
    return { text: e.text }
  })
  on('ui.toast', () => ({ value: undefined }))

  await $.session.start(START)
  await settle()

  expect(commands).toEqual(['/fast', '/effort xhigh'])
  expect(submitted).toEqual(['fix the bug'])
  daemon.detach()
})

test('the archive key has the Claude app archive this session, and says why not', async ($, on) => {
  const archive = { type: 'action', action: 'archive' }
  const daemon = fakeDaemon(on, [ATTACHED, STATUS, archive])
  const calls: object[] = []
  const answers = [
    { content: [], isError: false },
    { content: [{ type: 'text', text: 'Not archived: it is still working.' }], isError: true },
  ]
  on('mcp.call', (_, e) => {
    calls.push(e)
    const answer = answers.shift()
    if (answer === undefined) {
      throw new Error('$.mcp.call: no connected MCP tool "ccd_session_mgmt"')
    }
    return { value: answer }
  })
  const toasts: string[] = []
  on('ui.toast', (_, e) => {
    toasts.push(String(e.text))
    return { value: undefined }
  })

  await $.session.start(START)
  await settle()
  daemon.relay(archive) // refused by the app
  await settle()
  daemon.relay(archive) // a session the app doesn't run
  await settle()

  const call = { server: 'ccd_session_mgmt', tool: 'archive_session', args: { session_id: 'self', reason: 'Archived from the Codex Micro' } }
  expect(calls).toEqual([call, call, call])
  expect(toasts).toEqual([
    'Codex Micro: Not archived: it is still working.',
    'Codex Micro: only a session the Claude app runs can be archived',
  ])
  daemon.detach()
})

/** A session the SDK or `claude remote-control` started: nobody at a prompt yet. */
const HEADLESS = { cwd: '/tmp/project', surface: null, isInteractive: false } as const

test('a headless session takes a key once a phone attaches over Remote Control', async ($, on) => {
  const daemon = fakeDaemon(on, [ATTACHED, STATUS])
  on('turn.start', () => ({ turnId: 't1' }))
  on('session.attach', (_, e) => ({ clientId: e.clientId }))

  await $.session.start(HEADLESS)
  await $.turn.start({ turnId: 't1' } as never)
  await settle()
  // No key yet: nothing reaches the daemon.
  expect(daemon.sent).toEqual([])

  await $.session.attach({ surface: 'mobile', clientId: 'mobile:default' })
  await settle()
  await $.turn.start({ turnId: 't2' } as never)
  await settle()
  expect(daemon.sent).toEqual(['working'])
  daemon.detach()
})

test('a desktop session keeps its key through a reload, when no client attaches again', async ($, on) => {
  const daemon = fakeDaemon(on, [ATTACHED, STATUS])
  on('turn.start', () => ({ turnId: 't1' }))
  on('session.surfaces', () => ({ value: ['desktop'] }))

  // The reload's session.start: no person at a prompt, the app still drawing.
  await $.session.start(HEADLESS)
  await settle()
  await $.turn.start({ turnId: 't1' } as never)
  await settle()
  expect(daemon.sent).toEqual(['working'])
  daemon.detach()
})

test('a headless session takes a key on its first Remote Control prompt, not on a peer message', async ($, on) => {
  const daemon = fakeDaemon(on, [ATTACHED, STATUS])
  on('turn.start', () => ({ turnId: 't1' }))
  on('session.receive', (_, e) => ({ text: e.text }))

  await $.session.start(HEADLESS)
  await $.session.receive({ origin: { kind: 'peer-send-message' }, text: 'hi' } as never)
  await $.turn.start({ turnId: 't1' } as never)
  await settle()
  expect(daemon.sent).toEqual([])

  await $.session.receive({ origin: { kind: 'bridge' }, text: 'fix the bug' } as never)
  await settle()
  await $.turn.start({ turnId: 't2' } as never)
  await settle()
  expect(daemon.sent).toEqual(['working'])
  daemon.detach()
})

/** A command running in the background, as a Stop lists it. */
const shell = (id: string) => ({ id, type: 'shell', status: 'running', description: 'sleep 120', command: 'sleep 120' })

/** The notification queued as background work ends, or as a Monitor reports an event. */
function notification(id: string, status?: string) {
  const text = status === undefined
    ? `<task-notification>\n<task-id>${id}</task-id>\n<summary>Monitor event: "line"</summary>\n<event>line</event>\n</task-notification>`
    : `<task-notification>\n<task-id>${id}</task-id>\n<status>${status}</status>\n<summary>Background command ${status}</summary>\n</task-notification>`
  const message = { type: 'user', role: 'user', isMeta: true, content: [{ type: 'text', text }] }
  return { message, door: 'queue', origin: { kind: 'task-notification' }, uuid: `${id}-${status}` } as never
}

/** One turn of the main loop: its Stop lists the background work in flight. */
async function turn($: Engine, id: string, background: object[], crons: object[] = []) {
  await $.turn.start({ turnId: id } as never)
  await $.classic.Stop({ stop_hook_active: false, background_tasks: background, session_crons: crons } as never)
  await $.turn.complete({ turnId: id, reason: 'answer', answer: 'done', durationMs: 1, isAborted: false } as never)
}

/** The engine's side of a turn and its Stop, with a clock the test moves. */
function engine(on: On) {
  on('turn.start', (_, e) => ({ turnId: e.turnId }))
  on('turn.complete', () => ({ text: 'done' }))
  on('classic.Stop', () => ({}))
  on('classic.SubagentStop', () => ({}))
  on('prompt.edit', (_, e) => ({ text: e.text, cursor: e.cursor }))
  return mock.clock(on)
}

test('a turn that leaves work running in the background shows it until the turn that work starts', async ($, on) => {
  const daemon = fakeDaemon(on, [ATTACHED, STATUS])
  engine(on)
  await $.session.start(START)
  await settle()

  await turn($, 't1', [shell('b1')])
  await settle()
  expect(daemon.sent).toEqual(['working', 'background'])

  // The command ends; its notification starts a turn, which leaves none.
  await $.session.append(notification('b1', 'completed'))
  await turn($, 't2', [])
  await settle()
  expect(daemon.sent).toEqual(['working', 'background', 'working', 'unread'])

  // Only a scheduled cron: nothing runs now.
  const cron = { id: 'c1', schedule: '0 9 * * *', recurring: true, prompt: 'check the build' }
  await turn($, 't3', [], [cron])
  await settle()
  expect(daemon.sent.slice(4)).toEqual(['working', 'unread'])

  // An interrupted turn runs no Stop: what it leaves running is not known.
  await turn($, 't4', [shell('b4')])
  await $.turn.start({ turnId: 't5' } as never)
  await $.turn.complete({ turnId: 't5', reason: 'aborted', answer: '', durationMs: 1, isAborted: true } as never)
  await settle()
  expect(daemon.sent.slice(6)).toEqual(['working', 'background', 'working', 'idle'])
  daemon.detach()
})

test('background work that ends with no turn shows the answer behind it', async ($, on) => {
  const daemon = fakeDaemon(on, [ATTACHED, STATUS])
  const clock = engine(on)
  await $.session.start(START)
  await settle()

  const monitor = { id: 'm1', type: 'monitor', status: 'running', description: 'CI' }
  const agent = { id: 'a1', type: 'subagent', status: 'running', description: 'review', agent_type: 'Explore' }
  await turn($, 't1', [shell('b1'), monitor, agent])
  // A command stopped from the tasks list starts no turn.
  await $.session.append(notification('b1', 'killed'))
  // A subagent's Stop lists itself too, on its way out.
  const stop = { agent_id: 'a1', agent_type: 'Explore', agent_transcript_path: '', stop_hook_active: false }
  await $.classic.SubagentStop({ ...stop, background_tasks: [monitor, agent] } as never)
  // A Monitor's event is no end.
  await $.session.append(notification('m1'))
  await clock.advance(5000)
  expect(daemon.sent).toEqual(['working', 'background'])

  await $.session.append(notification('m1', 'completed'))
  await clock.advance(5000)
  expect(daemon.sent).toEqual(['working', 'background', 'unread'])
  daemon.detach()
})

test('typing in the prompt reads the answer behind background work; a turn that starts takes over', async ($, on) => {
  const daemon = fakeDaemon(on, [ATTACHED, STATUS])
  const clock = engine(on)
  await $.session.start(START)
  await settle()

  await turn($, 't1', [shell('b1')])
  // A key typed in the prompt box: the kit raises it, though its types leave it out.
  const prompt = $.prompt as unknown as { edit: (e: object) => Promise<unknown> }
  await prompt.edit({ origin: { kind: 'composer' }, text: '', cursor: 0, start: 0, end: 0, inputText: 'n' })
  await $.session.append(notification('b1', 'completed'))
  await clock.advance(5000)
  expect(daemon.sent).toEqual(['working', 'background', 'idle'])

  await turn($, 't2', [shell('b2')])
  await $.session.append(notification('b2', 'completed'))
  await $.turn.start({ turnId: 't3' } as never)
  await clock.advance(5000)
  expect(daemon.sent.slice(3)).toEqual(['working', 'background', 'working'])
  daemon.detach()
})

test('answers a permission prompt from the pad', async ($, on) => {
  const daemon = fakeDaemon(on, [ATTACHED, STATUS], ['allow', 'deny', null])
  let reachedDialog = 0
  on('classic.PermissionRequest', () => {
    reachedDialog++
    return {}
  })
  await $.session.start(START)
  await settle()

  const ask = { tool_name: 'Bash', tool_input: { command: 'ls' } } as never
  expect(await $.classic.PermissionRequest(ask)).toEqual({ decision: { behavior: 'allow' } })
  expect((await $.classic.PermissionRequest(ask)) as object).toMatchObject({ decision: { behavior: 'deny' } })
  // Unanswered from the pad, the prompt is left to the dialog.
  await $.classic.PermissionRequest(ask)
  expect(reachedDialog).toBe(1)
  daemon.detach()
})

const LIBRARY = {
  question: 'Which library?',
  header: 'Library',
  options: [
    { label: 'date-fns', description: '' },
    { label: 'Luxon', description: '' },
    { label: 'Day.js', description: '' },
  ],
  multiSelect: false,
}
const FORMAT = { ...LIBRARY, question: 'Which format?', header: 'Format' }

/** The question dialog's permission prompt, as the engine raises it. */
function asking(questions: object[]) {
  return { tool_name: 'AskUserQuestion', tool_input: { questions } } as never
}

/** An agent key pressed while the keys answer a question. */
const key = (n: number) => ({ type: 'action', action: 'pick', option: n - 1 })

test('the agent keys light a question and a key picks its answer', async ($, on) => {
  const daemon = fakeDaemon(on, [ATTACHED, STATUS], ['wait'])
  const toasts: string[] = []
  on('ui.toast', (_, e) => {
    toasts.push(String(e.text))
    return { value: undefined }
  })
  await $.session.start(START)
  await settle()

  const answered = $.classic.PermissionRequest(asking([LIBRARY]))
  await settle()
  // Lit on the pad, said in a toast, and above the dialog.
  expect(daemon.lit).toEqual([{ count: 3, ticked: [] }])
  expect(toasts).toEqual(['🎛 Library: press a lit key (A–C) to answer'])
  const props = { tool: 'AskUserQuestion', questions: [LIBRARY] }
  const ui = await $.ui.mount({ plugin: 'codex-micro', surface: 'terminal', component: 'AskUserQuestion', props } as never)
  expect((await ui.find({ type: 'Text', text: /lit key/ }))?.text).toBe('Codex Micro Library: press a lit key (A–C) to answer')

  daemon.relay(key(3))
  expect(await answered).toEqual({
    decision: { behavior: 'allow', updatedInput: { questions: [LIBRARY], answers: { 'Which library?': 'Day.js' } } },
  })
  await settle()
  // Answered: the keys let go, and nothing is drawn above the dialog.
  expect(daemon.lit.at(-1)).toEqual({ count: 0 })
  expect(await ui.find({ type: 'Text', text: /Codex Micro/ })).toBeUndefined()
  await ui.unmount()
  daemon.detach()
})

test('several questions are answered key by key; the check key waits for a pick; the cross dismisses', async ($, on) => {
  const daemon = fakeDaemon(on, [ATTACHED, STATUS], ['allow', 'wait', 'deny'])
  on('ui.toast', () => ({ value: undefined }))
  await $.session.start(START)
  await settle()

  const answered = $.classic.PermissionRequest(asking([LIBRARY, FORMAT]))
  await settle()
  daemon.relay(key(1))
  await settle()
  daemon.relay(key(2))
  expect(await answered).toEqual({
    decision: {
      behavior: 'allow',
      updatedInput: { questions: [LIBRARY, FORMAT], answers: { 'Which library?': 'date-fns', 'Which format?': 'Luxon' } },
    },
  })
  expect((await $.classic.PermissionRequest(asking([LIBRARY]))) as object).toMatchObject({
    decision: { behavior: 'deny' },
  })
  daemon.detach()
})

test('a multi-select: keys tick and untick, the check key answers once one is ticked', async ($, on) => {
  const daemon = fakeDaemon(on, [ATTACHED, STATUS], ['wait', 'wait'])
  on('ui.toast', () => ({ value: undefined }))
  await $.session.start(START)
  await settle()

  const answered = $.classic.PermissionRequest(asking([{ ...LIBRARY, multiSelect: true }]))
  await settle()
  daemon.press('allow') // nothing ticked yet: it waits
  await settle()
  for (const n of [1, 3, 1, 2]) {
    daemon.relay(key(n))
    await settle()
  }
  daemon.press('allow')
  expect((await answered) as object).toMatchObject({
    decision: { behavior: 'allow', updatedInput: { answers: { 'Which library?': 'Luxon, Day.js' } } },
  })
  await settle()
  const lit = (ticked: number[]) => ({ count: 3, ticked })
  expect(daemon.lit).toEqual([lit([]), lit([0]), lit([0, 2]), lit([2]), lit([1, 2]), { count: 0 }])
  daemon.detach()
})

test('a question with no options is left to the dialog', async ($, on) => {
  const daemon = fakeDaemon(on, [ATTACHED, STATUS], ['allow'])
  let reachedDialog = 0
  on('classic.PermissionRequest', () => {
    reachedDialog++
    return {}
  })
  await $.session.start(START)
  await settle()

  await $.classic.PermissionRequest(asking([{ question: 'Your name?', header: 'Name', options: [], multiSelect: false }]))
  expect(reachedDialog).toBe(1)
  daemon.detach()
})

/** The Claude app's tool that draws the next-step box as a turn ends. */
const NEXT_STEP = 'mcp__ccd_turn__wrap_up'

/** What the app answers a next-step call it draws. */
const SHOWN = [{ type: 'text', text: 'Shown in the next-step box. Your closing message is your answer to the user.' }]

const WORKTREES = {
  recap: 'All the work is committed.',
  ask: 'Remove the two leftover worktrees and their branches?',
  actions: [{ label: 'Remove them' }, { label: 'Keep them' }],
}

/**
 * The engine's side of turns that end on a next-step call, the app
 * answering it with `says`; and what reaches the prompt and the toasts.
 */
function nextStepEngine(on: On, says: () => unknown = () => SHOWN) {
  on('turn.start', (_, e) => ({ turnId: e.turnId }))
  on('turn.complete', () => ({ text: 'done' }))
  on('tool.call', { tool: NEXT_STEP }, () => ({ result: says() }) as never)
  const submitted: string[] = []
  on('prompt.submit', (_, e) => {
    submitted.push(e.text)
    return { text: e.text }
  })
  const toasts: string[] = []
  on('ui.toast', (_, e) => {
    toasts.push(String(e.text))
    return { value: undefined }
  })
  return { submitted, toasts }
}

/** A turn that ends on a next-step call with `input`. */
async function endsOn($: Engine, id: string, input: object) {
  await $.turn.start({ turnId: id } as never)
  await $.tool.call({ tool: NEXT_STEP, ...input } as never)
  await $.turn.complete({ turnId: id, reason: 'answer', answer: 'done', durationMs: 1, isAborted: false } as never)
  await settle()
}

test('a question in the next-step box waits on you, and the check key presses its first button', async ($, on) => {
  const daemon = fakeDaemon(on, [ATTACHED, STATUS], ['allow'])
  const { submitted, toasts } = nextStepEngine(on)
  await $.session.start(START)
  await settle()

  await endsOn($, 't1', WORKTREES)
  expect(daemon.sent).toEqual(['working', 'awaiting'])
  expect(toasts).toEqual(['🎛 ✓ Remove them · ✗ Keep them'])
  expect(submitted).toEqual(['Remove them'])
  daemon.detach()
})

test('the cross presses the second button; with one button alone it puts the question by', async ($, on) => {
  const daemon = fakeDaemon(on, [ATTACHED, STATUS], ['deny', 'deny'])
  const { submitted, toasts } = nextStepEngine(on)
  await $.session.start(START)
  await settle()

  await endsOn($, 't1', WORKTREES)
  expect(submitted).toEqual(['Keep them'])

  await endsOn($, 't2', { recap: 'Built.', ask: 'Try it on the pad?', actions: [{ label: 'Tried it' }] })
  expect(toasts.at(-1)).toBe('🎛 ✓ Tried it · ✗ not now')
  expect(submitted).toEqual(['Keep them'])
  expect(daemon.sent).toEqual(['working', 'awaiting', 'working', 'awaiting', 'idle'])
  daemon.detach()
})

test("the app's own buttons are asked for in words", async ($, on) => {
  const daemon = fakeDaemon(on, [ATTACHED, STATUS], ['allow'])
  const { submitted } = nextStepEngine(on)
  await $.session.start(START)
  await settle()

  await endsOn($, 't1', {
    recap: 'Done.',
    ask: 'Commit everything?',
    actions: [{ action: 'commit', label: 'Commit' }, { label: 'Not yet' }],
  })
  expect(submitted).toEqual(['Commit it'])
  daemon.detach()
})

test('a recap alone, or a question the app did not show, ends the turn as before', async ($, on) => {
  const daemon = fakeDaemon(on, [ATTACHED, STATUS])
  let says: unknown = SHOWN
  nextStepEngine(on, () => says)
  await $.session.start(START)
  await settle()

  await endsOn($, 't1', { recap: 'Nothing is pending.' })
  says = 'Not shown: commit does not hold right now (app actions available: none).'
  await endsOn($, 't2', { recap: 'Done.', ask: 'Commit everything?', actions: [{ action: 'commit' }] })
  expect(daemon.sent).toEqual(['working', 'unread', 'working', 'unread'])
  daemon.detach()
})

test('answering in the Claude app ends the wait on the pad', async ($, on) => {
  const daemon = fakeDaemon(on, [ATTACHED, STATUS], ['wait'])
  const { submitted } = nextStepEngine(on)
  await $.session.start(START)
  await settle()

  await endsOn($, 't1', WORKTREES)
  // The button in the app sends its answer, which starts a turn.
  await $.turn.start({ turnId: 't2' } as never)
  await settle()
  daemon.press('allow')
  await settle()
  expect(daemon.sent).toEqual(['working', 'awaiting', 'working'])
  expect(submitted).toEqual([])
  daemon.detach()
})

test('the question still waits on the pad after a reload', async ($, on) => {
  const daemon = fakeDaemon(on, [ATTACHED, STATUS], ['allow'])
  const { submitted, toasts } = nextStepEngine(on)
  const before = {
    state: 'awaiting',
    turnId: null,
    effort: null,
    choice: { ask: WORKTREES.ask, buttons: WORKTREES.actions },
  }
  on('state.get', (_, e) => ({ value: { value: e.key === 'reported' ? before : undefined, version: 1 } }) as never)

  await $.session.start(START)
  await settle()
  expect(daemon.sent).toEqual(['awaiting'])
  expect(toasts).toEqual([])
  expect(submitted).toEqual(['Remove them'])
  daemon.detach()
})
