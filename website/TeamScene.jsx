import React from 'react'

/**
 * @typedef {{ skin: string, hair: string }} Face
 * @typedef {Face & { shirt: string, trim: string, curls?: boolean, glasses?: boolean, bun?: boolean }} Person
 * @typedef {[keyof typeof people, keyof typeof people]} Pair
 */
const people = {
  Maya: { skin: '#b96946', hair: '#291934', shirt: '#ff9c67', trim: '#b94457', curls: true },
  Vik: { skin: '#ffb78c', hair: '#582b22', shirt: '#16182a', trim: '#080d1a', Portrait: Vik },
  Nora: { skin: '#e99a73', hair: '#14243d', shirt: '#b6a0ff', trim: '#6851bf', bun: true, glasses: true },
  Serge: { skin: '#ffbd99', hair: '#824831', shirt: '#4d76a1', trim: '#233f6a', Portrait: Serge },
}

/** @param {Face} props */
function Vik({ skin, hair }) {
  return <>
    <path fill={skin} d="M78 92Q77 59 118 59Q148 58 151 82L152 102L148 123Q145 141 136 145Q130 148 119 145L96 131L85 114Z"/>
    <path fill="#e98862" d="M80 90L100 67L110 73L101 91L101 115Q105 135 129 146L119 145L96 131L85 114Z"/>
    <path fill="#a46043" d="M76 107Q66 75 84 61Q103 48 127 63L102 75L97 103L88 118L81 115Z"/>
    <path fill="#793d2b" d="M73 93Q70 65 94 58L117 66L102 72L94 93L94 84L88 90L88 85Q79 87 73 93Z"/>
    <path fill={hair} d="M77 77Q79 61 92 55C100 41 116 45 132 45C151 45 161 58 149 75Q135 82 108 69Q93 62 77 77Z"/>
    <path fill="#a6522b" d="M90 60Q101 44 127 48Q109 49 107 64Q99 59 90 60ZM111 66Q113 48 139 49Q121 54 126 71ZM132 73Q126 57 147 54Q137 60 142 72Z"/>
    <path fill="#e9a061" d="M98 58Q107 49 118 49Q109 52 105 59ZM116 64Q119 55 130 53Q122 58 121 66ZM135 69Q133 62 142 57Q136 62 138 69Z"/>
    <ellipse cx="88" cy="106" rx="8" ry="10" fill={skin}/>
    <path d="M84 105q4-8 8 1l-3 2" stroke="#be5b45" fill="none" strokeWidth="2.5" strokeLinecap="round"/>
    <path className="vik-brow" fill={hair} d="M108 94Q116 86 130 93L130 96Q118 92 108 94Z"/>
    <path fill={hair} d="M140 94Q148 89 151 94L151 95L140 97Z"/>
    <g className="blink">
      <path fill="#fff3df" d="M112 101Q122 95 131 102Q123 110 112 101ZM140 102Q146 97 151 101Q147 109 140 102Z"/>
      <g className="vik-gaze">
        <circle cx="125" cy="102" r="3.6" fill="#3d2823"/>
        <circle cx="146.5" cy="102" r="2.9" fill="#3d2823"/>
        <circle cx="126" cy="100.7" r="1.2" fill="white"/>
        <circle cx="147" cy="101" r="1" fill="white"/>
      </g>
    </g>
    <path fill="#e78a62" d="M136 97Q137 105 143 112Q145 116 133 117L129 114L138 113Z"/>
    <path d="M119 125Q127 128 140 125" fill="none" stroke="#904433" strokeWidth="2.5" strokeLinecap="round"/>
    <path fill="#e69066" d="M126 132L136 132Q131 136 126 132Z"/>
  </>
}

/** @param {Face} props */
function Serge({ skin, hair }) {
  return <>
    <path fill="#542e29" d="M117 53C78 44 46 89 75 127L81 136L83 129L98 132L108 91L142 87Q144 54 117 53Z"/>
    <path fill={skin} d="M89 93Q96 60 124 62Q143 65 144 90L143 99L153 111Q155 115 145 116L142 132Q140 147 121 143Q97 139 90 114Z"/>
    <path fill="#ea8e71" d="M145 116Q132 116 136 110Q132 119 145 119ZM121 68Q97 79 102 116L88 112V80Z"/>
    <path fill={hair} d="M120 57Q145 51 143 81Q139 65 123 65Q102 68 98 98L91 120L81 130L80 124L75 129C46 85 81 36 120 57Z"/>
    <path fill="#bd7951" d="M71 103Q63 58 111 55Q74 62 71 103ZM82 103Q86 61 120 61Q93 68 82 103ZM122 58Q137 56 140 70Q135 60 122 58Z"/>
    <path fill="#68342b" d="M88 101Q82 110 80 119L83 104L78 111Q82 86 97 79Q89 91 88 101Z"/>
    <ellipse cx="94" cy="108" rx="7" ry="9" fill={skin}/>
    <path d="M91 108q2-6 6-1" stroke="#b55f52" strokeWidth="2.2" fill="none" strokeLinecap="round"/>
    <path fill={hair} d="M116 93Q122 86 133 90Q137 94 131 94Q123 92 116 95Z"/>
    <g className="blink">
      <path fill="#fff3dc" d="M119 101Q126 95 134 100Q129 108 119 101Z"/>
      <circle cx="129" cy="101" r="3.9" fill="#304761"/>
      <circle cx="130" cy="100" r="1.2" fill="white"/>
    </g>
    <path fill="#59372e" d="M99 96Q104 113 116 117Q125 111 136 114L146 117Q149 145 135 149L136 151L129 150L125 152Q100 149 98 118Z"/>
    <path fill="#784838" d="M114 124Q120 110 137 114L146 117L148 124L137 121Q129 121 114 124Z"/>
    <path d="M125 124Q132 130 142 124" fill="none" stroke={skin} strokeWidth="2.8" strokeLinecap="round"/>
    <path d="M104 115Q106 132 112 135M111 129Q114 139 120 141M126 139L128 146M133 136L133 142" fill="none" stroke="#bb8a70" strokeWidth="2" strokeLinecap="round"/>
  </>
}

/** @param {Person} props */
function Head({ hair, skin, shirt, trim, bun, curls, glasses }) {
  return <>
    <ellipse cx="107" cy="100" rx="38" ry="40" fill={hair}/>
    {bun && <circle cx="80" cy="63" r="23" fill={hair}/>}
    {curls && [[78,85],[92,70],[114,65],[135,72],[145,85],[76,104],[87,119]].map(([cx,cy]) =>
      <circle key={cx} cx={cx} cy={cy} r="15" fill={hair}/>)}
    <path fill={skin} d="M97 85Q125 72 142 92L144 105L152 116Q154 119 145 120L142 133Q139 145 119 141Q97 137 94 119Z"/>
    <path fill={hair} d="M85 111 81 89Q118 57 150 85Q139 101 108 90L100 115Z"/>
    <circle cx="96" cy="115" r="9" fill={skin}/>
    <path d="M92 115q3-5 7 1" stroke="#682b39" fill="none" strokeWidth="2" strokeLinecap="round"/>
    <path d="M124 100q6-3 11 1" stroke={hair} strokeWidth="3" fill="none" strokeLinecap="round"/>
    <ellipse className="blink" cx="132" cy="109" rx="2.7" ry="4" fill="#22162f"/>
    <path d="M131 126q4 5 10 1" stroke="#713443" strokeWidth="2.4" strokeLinecap="round" fill="none"/>
    {glasses && <g fill="none" stroke="#101c39" strokeWidth="3">
      <rect x="120" y="102" width="23" height="17" rx="6"/>
      <path d="M120 106 101 104M143 106h5"/>
    </g>}
    {!glasses && <g>
      <path d="M84 112C65 59 127 45 143 79" fill="none" stroke={trim} strokeWidth="7"/>
      <rect x="80" y="99" width="21" height="32" rx="10" fill={shirt} stroke={trim} strokeWidth="4"/>
      <rect x="83" y="106" width="6" height="17" rx="3" fill="#fff" opacity=".55"/>
    </g>}
  </>
}

/** @param {{ name: keyof typeof people, right: boolean, active: boolean }} props */
function Developer({ name, right, active }) {
  /** @type {Person & { Portrait?: typeof Head }} */
  const { skin, hair, shirt, trim, bun, Portrait = Head } = people[name]
  const isVik = name === 'Vik'
  const arm = isVik ? skin : shirt
  return <g transform={right ? 'translate(640 0) scale(-1 1)' : undefined}>
    <g className={active ? 'working' : 'waiting'}>
      <path fill="#141d3a" stroke="#566394" strokeWidth="3" d="M68 264 49 164Q47 151 61 150H92L127 256Z" />
      <path fill={hair} d="M74 107Q73 57 118 73L135 163H58Q74 141 74 107Z" opacity={bun ? 1 : 0} />
      <path fill={skin} d="M94 125V159L131 161L121 119Z" />
      <path fill="#592237" opacity=".45" d="M94 129V143L126 153L122 131Z" />
      <path fill={shirt} d="M70 246 73 185Q72 151 96 149Q111 166 127 150Q150 157 154 193L160 246Z" />
      <path fill={trim} d="M73 182Q113 163 116 204L123 229H158V250H70Z" />
      <path d="M90 151Q112 174 130 152" fill="none" stroke={trim} strokeWidth="5" />
      <g className="actor-head">
        <Portrait {...people[name]} />
      </g>
      {isVik ? <>
        <path d="M147 197 156 213 184 222" fill="none" stroke="#e58d66" strokeWidth="18" strokeLinecap="round"/>
        <path d="M139 202L126 182Q121 162 145 171L157 193Z" fill={trim}/>
        <path d="M140 202 157 193" stroke={shirt} strokeWidth="5"/>
        <g transform="translate(149 182) scale(-.86 .86)" stroke="#f0f6ff" strokeWidth="2" fill={shirt}>
          <path d="M4-9V9M15-5L4 0L15 5" fill="none"/>
          <circle cx="4" r="3.7"/>
          <circle cx="4" cy="-10" r="2.6"/>
          <circle cx="4" cy="10" r="2.6"/>
          <circle cx="15" cy="-5.5" r="2.6"/>
          <circle cx="15" cy="5.5" r="2.6"/>
          <text x="19" y="3" textLength="16" lengthAdjust="spacingAndGlyphs" fontSize="8" fontWeight="700" stroke="none" fill="#f0f6ff">kafka</text>
        </g>
      </> : <path d="M136 177 156 213 184 222" fill="none" stroke={trim} strokeWidth="19" strokeLinecap="round"/>}
      <g className="far-hand">
        <path d="M170 219q21-7 27 9h-30" fill={skin}/>
      </g>
      <g className="near-arm">
        <path d="M100 180 110 218" stroke={arm} strokeWidth="27" fill="none" strokeLinecap="round"/>
        {isVik && <g>
          <path d="M89 204L84 184C78 160 109 155 115 176L120 196Z" fill={shirt}/>
          <path d="M88 200L118 192M86 181Q86 165 101 166" stroke="#39425a" strokeWidth="2.5" fill="none" strokeLinecap="round"/>
        </g>}
        <g className="forearm">
          <path d="M110 218 150 225" stroke={arm} strokeWidth="27" strokeLinecap="round"/>
          <path className="fingers" d="M153 219q17-5 26 2l8 8h-34" fill={skin}/>
          <g className="thumb" transform="rotate(68 152 224)">
            <path d="M148 218h9l7-7q3-4 2-11q5-2 6 5l-1 9h9q5 0 4 5l-3 10q-1 4-7 4l-25-2Z" fill={skin}/>
            <path d="M184 219h-7m6 5h-7m5 5h-6" stroke="#542642" strokeWidth="1.5" opacity=".5"/>
          </g>
          <path d="M146 214 144 235" stroke={trim} strokeWidth="7"/>
          <path d="M118 226 135 229" stroke="white" opacity=".45" strokeWidth="3" strokeLinecap="round"/>
        </g>
      </g>
      <rect x="142" y="230" width="101" height="6" rx="3" fill="#bdcbee"/>
      <path d="M186 232 201 174Q202 170 207 170H260L244 232Z" stroke="#96adf2" strokeWidth="2" fill="#354980"/>
      <path d="M214 199 225 193 235 199 224 205Z M214 204 224 210 235 204 224 215Z" fill={active ? '#86ffdd' : '#99a9db'}/>
      <path d="M186 229 201 174" stroke={active ? '#9effdf' : '#7581bc'} strokeWidth="4" strokeLinecap="round"/>
      <path d="M7 236H275V247H7Z" fill="#7084c3"/>
      <path d="M16 247H264V283H16Z" fill="#172547"/>
      <g transform="translate(30 209)">
        <path d="M3 5C-10 0-10 23 5 20" stroke="#c4d5ff" strokeWidth="4" fill="none"/>
        <path d="M0 0H26L24 25H3Z" fill="#c4d5ff"/>
        <path className="steam" d="M9 -6q-5-5 0-10t0-10" fill="none" stroke="#c0d7ff" strokeWidth="2"/>
      </g>
      {active && <g transform={right ? "translate(218 131) scale(-1 1)" : "translate(218 131)"}><g className="confirmation">
        <circle r="16" fill="#83ffdc"/>
        <path d="M-7 0-2 5 8-6" stroke="#103851" strokeWidth="4" fill="none" strokeLinecap="round" strokeLinejoin="round"/>
      </g></g>}
    </g>
  </g>
}

/** @param {{ privateRepo: boolean }} props */
function Office({ privateRepo }) {
  return privateRepo ? <>
    <rect x="14" y="20" width="612" height="177" rx="10" fill="#262c63"/>
    <circle cx="473" cy="71" r="30" fill="#f7d2ff" opacity=".82"/>
    {[80,125,72,48,103,77,52,92,105,61,122,67].map((height,i) =>
      <g key={i} transform={`translate(${16+51*i} ${197-height})`}>
        <rect width="49" height={height} fill={i%2 ? '#363d78' : '#435794'}/>
        {Array.from({ length: 6 }, (_,n) =>
          <rect key={n} x={8+n%3*13} y={10+Math.floor(n/3)*15} width="7" height="8" fill={(n+i)%3 ? '#728ac4' : '#ffda9b'}/>)}
      </g>)}
    <path d="M164 20V197M476 20V197M14 197H626" stroke="#121c3d" strokeWidth="10"/>
  </> : <>
    <circle cx="43" cy="48" r="19" fill="#ffdfb5"/>
    <circle cx="51" cy="42" r="18" fill="#29375e"/>
    <path d="M14 115Q55 49 121 115L180 155H14Z" fill="#344b79"/>
    <path d="M14 126 14 92 50 118 120 93 145 126" fill="#193a59"/>
    <path d="M14 129H154M14 16V130M154 16V130" stroke="#16203a" strokeWidth="8" fill="none"/>
    <path d="M422 81H626" stroke="#111e3b" strokeWidth="7"/>
    <g transform="translate(576 80)">
      <path d="M20-14Q-16-48 3-43Q19-39 20-14M21-14Q20-69 30-56Q42-47 21-14M22-14Q39-51 48-37Q52-25 22-14" fill="#69d6ba"/>
      <path d="M6-23H39L35 0H10Z" fill="#ef986c"/>
    </g>
    <path d="M429 78V38H442V78" fill="#f2887e"/>
    <path d="M444 78V31H455V78" fill="#85b7ff"/>
    <path d="M458 78V42H467V78" fill="#ffda93"/>
  </>
}

/** @param {{ names: Pair, active: number, privateRepo: boolean, action: string, local?: boolean }} props */
export function TeamScene({ names, active, privateRepo, action, local }) {
  const id = privateRepo ? 'studio' : 'home'
  return <svg className="people" viewBox="0 0 640 282" role="img"
    aria-label={`${names[active]} at the keyboard, ${action}. ${names[1-active]} at the other desk.`}>
    <defs>
      <linearGradient id={id+'-wall'} x2="0" y2="1">
        <stop stopColor={privateRepo ? '#4e4589' : '#29375e'}/>
        <stop offset="1" stopColor="#10223f"/>
      </linearGradient>
    </defs>
    <rect width="640" height="282" fill={`url(#${id}-wall)`}/>
    <Office privateRepo={privateRepo}/>
    <path d="M320 0V282" stroke="#c1dcff" opacity=".12" strokeDasharray="3 7"/>
    <path d="M235 168Q234 68 286 68M354 68Q405 68 405 168" stroke="#a7c8ff" strokeDasharray="5 6" fill="none" strokeWidth="2"/>
    <g transform="translate(320 68)">
      <rect x="-36" y="-34" width="72" height="68" rx="18" fill="#101b38" stroke="#9abaff" strokeWidth="2"/>
      <path d="M-19-9 0-20 19-9V11L0 22-19 11Z" fill="#8678ff"/>
      <path d="M-19-9 0-20 19-9 0 2Z" fill="#b6cfff"/>
      <path d="M0 2 19-9V11L0 22Z" fill="#61d9ca"/>
      <path d="M-9-15 10-4V5" fill="none" stroke="#e6ffff" strokeWidth="4"/>
      {privateRepo && <g transform="translate(26 21)">
        <rect x="-12" y="-3" width="24" height="18" rx="4" fill="#ffdd8a"/>
        <path d="M-7-2V-6a7 7 0 0 1 14 0V-2" fill="none" stroke="#ffdd8a" strokeWidth="4"/>
        <circle cy="5" r="3" fill="#2c2651"/>
      </g>}
    </g>
    {!local && <g className={active ? 'download' : 'upload'}>
      <circle className="parcel" r="9" fill="#8bffdf" stroke="#f3fffb" strokeWidth="2"/>
    </g>}
    {names.map((name,i) => <g key={name}>
      <Developer name={name} right={i === 1} active={active===i}/>
      <text x={i ? 503 : 137} y="271" fill={active===i ? '#90ffe0' : '#c9d5f8'}
        fontSize="19" fontWeight="650" textAnchor="middle">{name}</text>
    </g>)}
  </svg>
}
