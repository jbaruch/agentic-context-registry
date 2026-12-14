import React, { useEffect, useState } from 'react'
import { createRoot } from 'react-dom/client'
import { ArrowDown, Check, CircleAlert, Pause, Play, RotateCcw } from 'lucide-react'
import { GlassButton, GlassCard, GlassTabs } from '@/components/liquid-glass'

const agents = [
  ['Claude Code', '.claude/skills/', 'Skill only'],
  ['Codex', '.codex/skills/', 'No scripts'],
  ['Cursor', '.cursor/skills/', 'Old copy'],
]
const modes = [
  { value: 'manual', label: 'Without ACR' },
  { value: 'package', label: 'With ACR' },
]

function usePlayback(selector, count) {
  const [visible, setVisible] = useState(false)
  const [step, setStep] = useState(0)
  const [playback, setPlayback] = useState('playing')
  useEffect(() => {
    const observer = new IntersectionObserver(([entry]) => {
      setVisible(entry.isIntersecting)
    }, { threshold: 0.45 })
    observer.observe(document.querySelector(selector))
    return () => observer.disconnect()
  }, [selector])

  const paused = playback === 'paused'
  const finished = playback === 'finished'
  function choose(index) {
    setStep(index)
    setPlayback('finished')
  }
  function toggle() {
    if (finished) setStep(0)
    setPlayback(paused || finished ? 'playing' : 'paused')
  }
  function advance() {
    if (step + 1 === count) setPlayback('finished')
    else setStep(step + 1)
  }
  const button = <GlassButton aria-label={finished ? 'Replay' : paused ? 'Play' : 'Pause'}
    className="w-10 !px-0" onClick={toggle}
    icon={finished ? <RotateCcw /> : paused ? <Play /> : <Pause />} />
  const progress = <div className="progress" onAnimationEnd={advance} />
  return { step, choose, button, progress, state: !visible && !finished ? 'paused' : playback }
}

function Demo() {
  const { step, choose, button, progress, state } = usePlayback('#demo', modes.length)
  const packaged = step === 1
  return <>
    <svg className="waves" viewBox="0 0 520 280" preserveAspectRatio="none" aria-hidden="true">
      {Array.from({ length: 26 }, (_, i) =>
        <path key={i} d={`M -40 ${76 + i * 6} C 170 ${355 - i * 6}, 304 ${-138 + i * 6}, 570 ${92 + i * 6}`} />
      )}
    </svg>
    <div className="transport">
      <GlassTabs className="bg-slate-950/50! [&_[role=radio]]:text-white!" highlightClassName="bg-indigo-500" aria-label="Compare installation methods" options={modes} value={modes[step].value}
        onValueChange={value => choose(modes.findIndex(mode => mode.value === value))} />
      {button}
    </div>
    <div key={step} className={'flow ' + state}>
      <GlassCard className="source px-2 py-4" tint={0.64}>
        <div className="caption">{packaged ? 'Agentic UniFi · v0.1.1' : 'Manual setup · GitHub'}</div>
        <code>{packaged ? 'acr install jbaruch/agentic-unifi' : 'Copy SKILL.md × 3'}</code>
      </GlassCard>
      <div className="files">
        {agents.map(([name, path, gap]) =>
          <div key={name} className={'file ' + (packaged ? 'current' : 'stale')}>
            <div><b>{name}</b><code>{path}</code></div>
            <span>{packaged ? <Check aria-label="Installed" /> : <CircleAlert aria-label="Incomplete" />}
              {packaged ? '4 skills' : gap}</span>
          </div>
        )}
      </div>
      <p>{packaged ? 'Each selected agent gets the same four skills, helper scripts and reference files.' : 'Your teammate copied the instructions. Where are the scripts they call? Who copies the next fix?'}</p>
      {progress}
    </div>
    <div className="local">Next release · Run acr update to refresh unpinned plugins.</div>
  </>
}

createRoot(document.querySelector('#demo')).render(<Demo />)
createRoot(document.querySelector('#cta')).render(<>
  <GlassButton asChild size="lg" material="tinted" className="bg-teal-200 text-slate-950"
    icon={<ArrowDown />}><a href="#try">Install a plugin</a></GlassButton>
  <a className="author" href="https://github.com/jbaruch/agentic-context-registry/blob/main/docs/plugin-authoring.md">Publish your own ↗</a>
</>)

const scenes = [
  {
    label: 'Ticket', title: 'The skill takes the wrong path',
    text: '“Fix a ticket” matches both docs and code. The agent starts changing how tests run.',
    lines: ['#42  Update the README', '├─ docs    README.md', '└─ code    test-runner.js   ✕'],
  },
  {
    label: 'Fix', title: 'Put each job in the right place',
    text: 'You narrow the skill description. A script reads the current command, a rule sets the docs style and a hook checks the edit scope.',
    lines: ['skill    Route docs tickets', 'script   Read the test command', 'rule     Apply Markdown style', 'hook     Check files before edits'],
  },
  {
    label: 'Ship', title: 'Release all four together',
    text: 'Replay the ticket to verify the fix. List all four parts in agent-plugin.yaml and publish a GitHub Release. Projects following latest can now pull it.',
    lines: ['team/tickets    v1.3.0', '├─ skill + script', '└─ rule + hook', '$ acr update'],
  },
  {
    label: 'Result', title: 'Same ticket, another laptop',
    text: 'Your teammate reruns the task with the updated plugin. This time the agent changes one line of documentation. The test runner stays untouched.',
    lines: ['README.md', '− Run npm test', '+ Run pnpm test', '✓ 1 file changed'],
  },
]

function Story() {
  const { step, choose, button, progress, state } = usePlayback('#story', scenes.length)
  const scene = scenes[step]
  return <>
    <div className="transport">
      <span className="caption">Example · 0{step + 1} / 04</span>
      {button}
    </div>
    <div className="chapters">
      {scenes.map(({ label }, i) =>
        <button key={label} aria-pressed={step === i} onClick={() => choose(i)}>{label}</button>
      )}
    </div>
    <div className={'flow ' + state} key={step}>
      {progress}
      <div className="frame">
        <h3>{scene.title}</h3>
        <p>{scene.text}</p>
        <div className="snippet">
          {scene.lines.map(line => <code key={line}>{line}</code>)}
        </div>
      </div>
    </div>
  </>
}

createRoot(document.querySelector('#story')).render(<Story />)
