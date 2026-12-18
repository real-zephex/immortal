# Hyperframes Composition Brief: Immortal Agent

## Objective
Create a short launch-style brag video for Immortal Agent — a tiny Go agent runtime that stays alive after the model finishes.

## Output
- Composition directory: `brag-output/composition/`
- Rendered video: `brag-output/brag.mp4`
- Format: landscape — 1920x1080
- Duration: 20 seconds

## Source Material
- Project root: /home/zephex/Github/immortal
- Primary files read: README.md, main.go, tui/styles.go, tui/tui.go, utils/webserver.go
- Product name: Immortal Agent
- Tagline / strongest claim: "Most agents die after one answer." / "stays alive after the model finishes"
- Key UI or visual moment to recreate: the Bubble Tea TUI — mauve `🤖 IMMORTAL AGENT` header badge, model chip, `● READY / ◐ THINKING` status pill, teal-bordered `TOOL:name|||summary|||details` log lines, rounded input box
- Copy that must appear verbatim:
  - Most agents die after one answer.
  - 🤖 IMMORTAL AGENT
  - ● READY. Forever.
  - go build -o immortal

## Creative Direction
- Tone preset: cinematic
- Creative direction: dead-serious immortal-machine trailer
- Interpretation: Trailer pacing with dramatic reveals and long holds; heavy display type, full-bleed scenes, slow crossfades with scale. Nothing winks — the joke lands because the delivery is straight.
- Angle: A dead-serious immortal-machine trailer for a tiny Go binary. Every other agent dies after one final response. This one doesn't.
- Hook: Black screen. "Most agents die after one answer." slams in full-bleed (first 2–3 seconds).
- Outro / punchline: `● READY. Forever.` then logo lockup + `go build -o immortal`. Cut to black.
- Avoid:
  - Generic SaaS language
  - Abstract filler visuals
  - Unrelated visual redesign

## Visual Identity
- Background: #1e1e2e (mantle #181825 for header/footer bars)
- Text: #cdd6f4
- Accent: #cba6f7 (mauve — logo badge, assistant border)
- Secondary accents: #94e2d5 teal (tool calls), #89b4fa blue (user), #a6e3a1 green (READY), #f9e2af yellow (THINKING), border #45475a
- Display font: JetBrains Mono, ui-monospace, monospace (terminal-native; no webfont in project)
- Body font: JetBrains Mono, ui-monospace, monospace
- Visual references from the project: TUI header bar, TOOL log lines with left teal border, rounded input box, status pills

## Storyboard
Use the storyboard in `brag-output/brag-plan.md` as the creative contract.

Scene summary:
1. Most agents die — 3s — hook block slams in on #181825, hold settled
2. IMMORTAL reveal — 4s — mauve badge hero + model chip + THINKING→READY flip + subline
3. Watch it work — 5s — recreated terminal: typed user line, THINKING, teal TOOL:bash_tool log, answer, back to READY
4. Four ways to wake it — 4s — 4 cards arrive one by one: TUI / Web :8080 / Telegram / File
5. READY. Forever. — 4s — payoff line + logo lockup + build command, hold to black

## Audio
- Audio role: cinematic support
- Audio arc: low swell under the hook → lift on the hero badge → working rhythm under the terminal demo → card ticks → one resonant bell over the outro fade
- Music: happy-beats-business-moves-vol-12-by-ende-dot-app.mp3 (already copied to composition/assets/music/)
- Music treatment: start 0s, volume 0.32, fade out over final 1.5s; let the outro bell ring over the bed
- Music cue guidance: preset `happy-beats-business-moves-vol-12-by-ende-dot-app` (~110 BPM). Optional locks: answer payoff → 8.74s; input set-complete → 13.11s; outro logo → 17.47s. Card arrivals snap to consecutive beats near 12–14s (12.02, 12.55, 13.11, 13.64). Hints only — readability first.
- Audio-reactive treatment: subtle stand-in — slow GSAP glow pulse on the badge/terminal presence (extraction helper unavailable in this environment; no waveform/equalizer visuals of any kind)
- Audio-coupled moments:
  - Scene 1 hook slam — deep impact on land
  - Scene 2 READY flip — soft announcement cue
  - Scene 3 typed user line + tool-log payoff — click on send, announcement on answer+READY
  - Scene 4 four cards — card-by-card place sounds
  - Scene 5 final logo — one resonant bell, let it ring
- SFX selection guidance: low high-frequency-risk files, cinematic restraint (3 big moments max); card sounds for the card sequence, clicks for simulated typing, bell for the logo payoff
- SFX analysis guidance: skills/brag sfx-analysis.json reviewed — prefer impactSoft_medium_*, bong_001, click_003, card-place-*
- Exact SFX choice: Hyperframes chooses filenames/timestamps/density/volume based on implemented animation (suggested: impactSoft_medium_001, bong_001, click_003, impactSoft_medium_003, card-place-1..4, impactBell_heavy_000)
- Audio files: music already in `brag-output/composition/assets/music/`; copy selected SFX into `brag-output/composition/assets/sfx/...`

## Hyperframes Instructions
Build with current Hyperframes conventions (composition contract + data-* timing, GSAP motion, seek-safe keyframes, check/render workflow). /brag is its own workflow: no entry-point interview, no generic promo workflow. Prefer native Hyperframes conventions over anything in /brag.

Requirements:
- Show at least one real UI, copy, or visual element from the source project.
- Keep all text readable in the final render.
- Keep the video within 15-25 seconds (target: 20s).
- Include the planned music/SFX layer.
- Treat /brag audio notes as guidance, not a fixed cue sheet. Choose SFX after the visual animation exists.
- Treat music cue metadata as optional timing hints. Ignore cues that hurt readability, scene pacing, or the product story.
- Major reveals may move toward nearby strong cues within about 0.15s. Smaller entrances may align to nearby beat points within about 0.10s. Use only 1-3 strong cue locks unless the edit clearly benefits from more.
- Use SFX to support motion and interaction; restraint when the edit is already busy.
- Honor planned music treatment (fade-out, final bell ringing over music).
- Use local assets for audio; keep the CDN GSAP runtime as scaffolded.
- Run `hyperframes check` before render — it is brag's single gate.
