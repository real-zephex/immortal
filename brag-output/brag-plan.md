# Brag Plan: Immortal Agent

## What is this app?
Immortal Agent is a small Go agent runtime that stays alive after the model finishes — one process that keeps waiting for the next TUI, Web, Telegram, or file input instead of dying after one answer.

## The angle
A dead-serious immortal-machine trailer for a tiny Go binary. Every other agent dies after one final response. This one doesn't. The humor comes from treating SQLite persistence + a Bubble Tea TUI like blockbuster immortality — because for agents, staying alive actually is the superpower.

## Hook (first 2-3 seconds)
Black screen. One line slams in full-bleed: "Most agents die after one answer." Hold. That's the whole fear — stated like a movie trailer.

## Key moments (the middle)
- The mauve `🤖 IMMORTAL AGENT` TUI header badge recreated at full scale, with `● READY` status flipping from `◐ THINKING`.
- A live terminal moment: user line typed in → `TOOL:bash_tool|||...` teal tool-call log streams → final assistant answer lands, process stays alive.
- The four input paths arriving one by one: TUI / WebSocket Web UI / Telegram / File polling (`messages.txt` → `responses.txt`).

## Outro / punchline
`● READY. Forever.` Then the logo lockup: IMMORTAL AGENT + `go build -o immortal`. Cut to black.

## User flow worth showing
Type a message in TUI → agent shows THINKING + streams real-time `TOOL:name|||summary|||details` logs → final answer persists to SQLite + `responses.txt`, process returns to `● READY` and waits for the next event (Telegram / Web / file write wakes it again).

## Tone
- Preset: cinematic
- Creative direction: dead-serious immortal-machine trailer
- Interpretation: Trailer pacing with dramatic reveals and long holds; heavy display type, full-bleed scenes, slow crossfades with scale. The joke lands because nothing winks.

## Format: landscape — 1920x1080
## Duration: 20 seconds

## Visual identity (from the project)
- Background: #1e1e2e (ColorBase; mantle #181825 for header/footer bars)
- Accent: #cba6f7 (mauve — logo badge, assistant border)
- Text: #cdd6f4 (primary text)
- Secondary accents: #94e2d5 (teal — tool calls), #89b4fa (blue — user messages), #a6e3a1 (green — READY), #f9e2af (yellow — THINKING)
- Display font: JetBrains Mono, ui-monospace, monospace (terminal-native; project has no webfont)
- Body font: JetBrains Mono, ui-monospace, monospace
- Strongest visual element: the TUI header — mauve `🤖 IMMORTAL AGENT` badge + model badge + `● READY / ◐ THINKING` status, with teal-bordered tool-call log lines

## Share copy (draft)
Most agents die after one answer. Immortal Agent doesn't. TUI, Web, Telegram, and file polling — one Go process that stays ● READY forever.

## Audio direction
- Role: cinematic support
- Music: happy-beats-business-moves-vol-12-by-ende-dot-app.mp3 (steady and clean, 109.96 BPM)
- Music treatment: start at 0s, volume 0.32, fade out over final 1.5s; let the outro logo hit ring over the bed
- Music cue guidance: preset `happy-beats-business-moves-vol-12-by-ende-dot-app.music-cues.json`, tempo ~110 BPM. Strong-cue candidates in the 0–20s window: 8.74s, 10.93s, 13.11s, 17.47s, 18.56s, 19.66s. Beat grid ~0.55s spacing (0.56, 1.09, 1.64, 2.19, 2.73, 3.27, 3.82 … 19.66, 20.19). Suggested locks: TUI tool-call payoff → 8.74s; input-paths reveal → 13.11s; outro logo → 17.47s or 18.56s. Sequential input-path cards snap to consecutive beats near 12–14s. Optional hints only — readability first.
- Audio-reactive treatment: subtle; use music RMS/bass to make the mauve badge glow and terminal card presence breathe. No waveform/equalizer visuals.
- SFX posture: sparse cinematic — 3 big ones max, motion-matched, professional restraint
- Audio-coupled moments:
  - Scene 1 hook text slam — deep impact on land
  - Scene 3 simulated typing + tool-log stream — soft clicks/ticks, then announcement cue on answer payoff
  - Scene 4 four input-path cards arriving one by one — card-by-card sequence
  - Scene 5 final logo — one resonant bell that rings over the music fade
- Restraint rule: music and SFX must never fight the terminal realism — no SFX under every character, no swelling over readable code lines

## Storyboard

### Scene 1 — Most agents die — 3s
What's on screen: near-black (#181825) full-bleed. One heavy line centers: "Most agents die" then second line "after one answer." Product material: verbatim motive from README ("a run starts with one input… the run is over").
Sequential/interaction: none — two lines arrive as one dramatic block, then hold settled for reading (11 words ≈ 3s floor is tight; keep copy to these 7 words + hold).
Audio intent: low swell under silence, then weight on the land
Audio-coupled idea: single deep impact when the block settles
Music: steady clean bed, low
Transition mood: dramatic → Scene 2

### Scene 2 — IMMORTAL reveal — 4s
What's on screen: mauve `🤖 IMMORTAL AGENT` badge recreated at hero scale on #1e1e2e, model chip `deepseek-v4-flash`, status pill flipping `◐ THINKING → ● READY`. Subline: "stays alive after the model finishes."
Sequential/interaction: status pill flips mid-scene (simulated state change)
Audio intent: lift — the hero arrives
Audio-coupled idea: soft announcement cue on the READY flip
Music: bed continues, slight lift
Transition mood: dramatic crossfade with scale → Scene 3

### Scene 3 — Watch it work — 5s
What's on screen: recreated Bubble Tea terminal window (rounded border #45475a, header + viewport + input box). User line types: "summarize responses.txt". `◐ THINKING` spins. Teal tool log streams: `TOOL:bash_tool|||ran summary|||done`. Final assistant line lands. Status returns to `● READY`.
Sequential/interaction: yes — typed user text, then tool log slides in, then answer fades up, then status flips back to READY
Audio intent: busy-but-controlled working rhythm, then payoff
Audio-coupled idea: simulated typing ticks for the user line; card/announcement cue when the answer + READY land together
Music: bed ticks along; beat-lock the answer payoff near 8.74s
Transition mood: clean → Scene 4

### Scene 4 — Four ways to wake it — 4s
What's on screen: four cards in a row on #1e1e2e: TUI / Web :8080 / Telegram / File `messages.txt → responses.txt`. Each with one real detail (Bubble Tea; real-time tool visibility; voice via Groq Whisper; SQLite `~/.immortal-agent.db`).
Sequential/interaction: yes — 4 cards arrive one by one on consecutive beats near 12–14s, then hold the full set
Audio intent: rhythmic stacking, each arrival earns its tick
Audio-coupled idea: card-by-card sequence (card-place sounds); hold full set for reading
Music: beat-grid reveals; major set-complete near 13.11s
Transition mood: soft → Scene 5

### Scene 5 — READY. Forever. — 4s
What's on screen: `● READY. Forever.` huge, then logo lockup `IMMORTAL AGENT` + `go build -o immortal` + `./immortal`. Silence-feel hold.
Sequential/interaction: none — one payoff, long hold
Audio intent: final swell, then one resonant bell over the music fade
Audio-coupled idea: final logo hit, let it ring
Music: fade out over final 1.5s
Transition mood: hold to black, end

**Music mood for this video:** cinematic
**Audio summary:** Steady clean bed under a trailer arc — deep hook hit, lift on the hero badge, working rhythm under the terminal demo, card ticks for the four inputs, one resonant bell on the forever logo.
