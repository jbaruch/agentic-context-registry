import React, { useEffect, useState } from 'react'
import { TeamScene } from './TeamScene.jsx'
import { Catalog } from './Catalog.jsx'
import './team.css'
import { createRoot } from 'react-dom/client'
import { ArrowDown, Check, CircleAlert, Pause, Play, RotateCcw } from 'lucide-react'
import { GlassButton, GlassCard, GlassLens, GlassTabs } from '@/components/liquid-glass'

const agents = [
  ['Claude Code', '.claude/skills/'],
  ['Cursor', '.cursor/skills/'],
  ['Codex', '.codex/skills/'],
  ['Grok, GitHub Copilot CLI and Antigravity', '.agents/skills/'],
]
const modes = [
  { value: 'manual', label: 'Without ACR' },
  { value: 'package', label: 'With ACR' },
]

/** @param {string} id */
function element(id) {
  const node = document.getElementById(id)
  if (!node) throw new Error('Missing landing page element #' + id)
  return node
}

/**
 * @param {string} id
 * @param {number} count
 */
function usePlayback(id, count, animateSelection = false) {
  const [visible, setVisible] = useState(false)
  const [step, setStep] = useState(0)
  const [playback, setPlayback] = useState('playing')
  useEffect(() => {
    const observer = new IntersectionObserver(([entry]) => {
      setVisible(entry.isIntersecting)
    }, { threshold: 0.45 })
    observer.observe(element(id))
    return () => observer.disconnect()
  }, [id])

  const paused = playback === 'paused'
  const finished = playback === 'finished'
  /** @param {number} index */
  function choose(index) {
    setStep(index)
    setPlayback(animateSelection ? 'playing' : 'finished')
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
  const { step, choose, button, progress, state } = usePlayback('demo', modes.length)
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
        <div className="caption">{packaged ? 'Agentic UniFi · v0.1.1' : 'Agentic UniFi · unifi-doctor'}</div>
        <code>{packaged ? 'acr install jbaruch/agentic-unifi' : 'Copy SKILL.md'}</code>
      </GlassCard>
      <div className="files">
        {agents.map(([name, path]) =>
          <div key={name} className={'file ' + (packaged ? 'current' : 'stale')}>
            <div><b>{name}</b><code>{path}</code></div>
            <span>{packaged ? <Check aria-label="Installed" /> : <CircleAlert aria-label="Incomplete" />}
              {packaged ? '4 skills' : 'No doctor.py'}</span>
          </div>
        )}
      </div>
      <p>{packaged ? <>
        The install includes support files for all four skills. One project uses Claude Code and Cursor.
        The other uses Codex and enables <code>sharedSkills: true</code> for the shared tree.
      </> : 'SKILL.md tells the agent to run doctor.py, a script in another skill.'}</p>
      {progress}
    </div>
    <div className="local"><a href="#support">Supported agents and hook events ↓</a></div>
  </>
}

createRoot(element('demo')).render(<Demo />)
createRoot(element('cta')).render(<>
  <GlassButton asChild size="lg" material="tinted" className="bg-teal-200 text-slate-950"
    icon={<ArrowDown />}><a href="#try">Install a plugin</a></GlassButton>
  <a className="author" href="https://github.com/jbaruch/agentic-context-registry/blob/main/docs/plugin-authoring.md">Publish your own ↗</a>
</>)

const scenes = [
  {
    label: 'Release', title: 'The new hook skips generated files',
    text: 'Nora publishes v1.3.0. Three teams still have the old hook.',
  },
  {
    label: 'Auto', title: 'Web updates at session start',
    text: 'Web follows latest. At the next check, the default install policy applies the fix and ACR asks the developer to restart the agent.',
  },
  {
    label: 'Review', title: 'Mobile reviews the diff first',
    text: 'The outdated policy gives Serge a notice about v1.3.0 and leaves his files alone.',
  },
  {
    label: 'Pin', title: 'API stays on v1.2.0',
    text: 'The API team pinned a full commit SHA. The fix has to wait until the team changes the pin.',
  },
]

function Story() {
  const { step, choose, button, progress, state } = usePlayback('story', scenes.length)
  const scene = scenes[step]
  return <>
    <div className="transport">
      <span className="caption">Hook update · 0{step + 1} / 04</span>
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
        <div className="rollout">
          {['Web', 'Mobile', 'API'].map((team, i) =>
            <div key={team} className={step === i + 1 ? 'active' : ''}>
              <b>{team}</b>
              <span>{step > i ? ['Updated', 'Review available', 'Pinned'][i] : 'Waiting'}</span>
              <code>{step > 0 && i === 0 ? 'v1.3.0' : 'v1.2.0'}</code>
            </div>
          )}
        </div>
      </div>
    </div>
  </>
}

createRoot(element('story')).render(<Story />)

const audiences = [
  { id: 'oss', label: 'Open Source' },
  { id: 'enterprise', label: 'Enterprise' },
]

function audienceFromUrl() {
  return audiences.find(({ id }) => location.hash === '#' + id || location.hash === '#' + id + '-scene')?.id
}

function AudienceTabs() {
  const [active, setActive] = useState(() => audienceFromUrl() ?? 'oss')

  useEffect(() => {
    function followLink() {
      const id = audienceFromUrl()
      if (!id) return
      setActive(id)
      // Initial fragment navigation can precede the scene getting its height.
      element(location.hash.slice(1)).scrollIntoView()
    }
    followLink()
    window.addEventListener('hashchange', followLink)
    return () => window.removeEventListener('hashchange', followLink)
  }, [])

  /** @param {string} id */
  function select(id) {
    setActive(id)
    history.replaceState(history.state, '', '#' + id)
  }

  /** @param {React.KeyboardEvent<HTMLDivElement>} event */
  function navigate(event) {
    const other = active === 'oss' ? 'enterprise' : 'oss'
    /** @type {Partial<Record<string, string>>} */
    const destinations = { ArrowLeft: other, ArrowRight: other, Home: 'oss', End: 'enterprise' }
    const next = destinations[event.key]
    if (!next) return
    event.preventDefault()
    select(next)
    element(next + '-tab').focus()
  }

  return <div role="tablist" aria-label="Distribution examples" data-glass-host=""
    className="relative isolate" onKeyDown={navigate}>
    <GlassLens value={active} />
    {audiences.map(({ id, label }) =>
      <button type="button" key={id} id={id + '-tab'} role="tab" aria-selected={active === id}
        aria-controls={id} tabIndex={active === id ? 0 : -1} onClick={() => select(id)}>
        {active === id && <span aria-hidden="true" data-glass-highlight=""
          className="absolute inset-0 rounded-full bg-indigo-600 [[data-glass-moving]_&]:opacity-0" />}
        <span className="relative z-20">{label}</span>
      </button>
    )}
  </div>
}

for (const { id } of audiences) {
  const panel = element(id)
  panel.setAttribute('role', 'tabpanel')
  panel.setAttribute('aria-labelledby', id + '-tab')
  panel.tabIndex = 0
}
const community = [
  {
    label: 'Publish', actor: 0, action: 'publishing Agentic UniFi',
    command: 'acr publish',
    outcome: 'Agentic UniFi v0.1.1 is available on GitHub.',
    caption: 'Maya tags the commit with all four skills and publishes from a clean checkout.',
  },
  {
    label: 'Install', actor: 1, action: 'installing all four skills',
    command: 'acr install jbaruch/agentic-unifi',
    outcome: '4 skills installed · support files included',
    caption: 'Vik reviews the plugin, then installs it for the agents configured in his project.',
  },
  {
    label: 'Check', actor: 1, action: 'checking the installed files against the lockfile',
    command: 'acr check',
    outcome: 'The installed skills have the expected files.',
    caption: 'Vik checks the installed files against the lockfile without connecting to a UniFi controller.',
    local: true,
  },
]

const company = [
  {
    label: 'Release', actor: 0, action: 'publishing the hook fix to a private repo',
    command: 'acr publish',
    outcome: 'Private release · acme/review-policy v1.3.0',
    caption: 'Nora fixes the hook that kept flagging generated files.',
  },
  {
    label: 'Inspect', actor: 1, action: 'checking for a new version of the hook',
    command: 'acr outdated',
    outcome: 'v1.2.0 installed · v1.3.0 available',
    caption: 'Serge checks for a fix without changing the installed hook.',
  },
  {
    label: 'Lock', actor: 1, action: 'updating the lockfile on a branch',
    command: 'acr update acme/review-policy --lock-only',
    outcome: 'v1.3.0 locked · v1.2.0 still active',
    caption: 'Serge reviews the hook at the exact commit recorded in the new lockfile.',
  },
  {
    label: 'Apply', actor: 1, action: 'applying the reviewed hook',
    command: 'acr realize',
    outcome: 'Review rules and hook updated to v1.3.0.',
    caption: 'CI runs acr verify on Serge\'s pull request. After pulling the fix, his teammates restart Codex.',
  },
]

/**
 * @param {{ id: string, names: import('./TeamScene.jsx').Pair, roles: [string, string],
 *   steps: typeof community, privateRepo?: boolean }} props
 */
function Walkthrough({ id, names, roles, steps, privateRepo = false }) {
  const { step, choose, button, progress, state } = usePlayback(id, steps.length, true)
  const scene = steps[step]
  /** @type {React.CSSProperties & { '--letters': number }} */
  const commandStyle = { '--letters': scene.command.length }
  return <>
    <div className="transport">
      <div className="chapters">
        {steps.map(({ label }, i) =>
          <button key={label} aria-pressed={step === i} onClick={() => choose(i)}>{label}</button>
        )}
      </div>
      {button}
    </div>
    <div className={'flow ' + state} key={step}>
      <TeamScene names={names} active={scene.actor} privateRepo={privateRepo} action={scene.action} local={scene.local}/>
      <div className="terminal">
        <div className="who">{names[scene.actor]} · {roles[scene.actor]}</div>
        <code style={commandStyle}>{scene.command.split(' ').map((word, index) =>
          <React.Fragment key={index}>{index > 0 && ' '}<span>{word}</span></React.Fragment>
        )}</code>
        <div className="response">{scene.outcome}</div>
      </div>
      {progress}
      <p>{scene.caption}</p>
    </div>
  </>
}

createRoot(element('oss-scene')).render(
  <Walkthrough id="oss-scene" steps={community} names={['Maya', 'Vik']} roles={['Maintainer', 'Developer']} />
)
createRoot(element('enterprise-scene')).render(
  <Walkthrough id="enterprise-scene" steps={company} names={['Nora', 'Serge']} roles={['Platform engineer', 'Service owner']} privateRepo />
)
createRoot(element('team-tabs')).render(<AudienceTabs />)
createRoot(element('catalog-app')).render(<Catalog />)
