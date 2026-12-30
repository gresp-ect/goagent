---
name: svg-html-animation
description: Lightweight 4-phase engineering workflow for interactive 2D SVG/HTML animations (anchor tables, 2-bone IK kinematics, layered flat shading, and capped headless verification).
---

# SVG / HTML 2D Visual Animation Workflow

Follow this compact 4-phase workflow whenever asked to create or animate a 2D scene in SVG or HTML. Target <= 15-25 steps total; avoid sprawling micro-edit loops.

## Phase 1: Coordinate & Anchor Table (Before Paths)
1. Optionally create one short `todo_write` checklist (`Plan -> Build -> Verify & Refine -> Deliver`).
2. Define one explicit `viewBox` (e.g. `0 0 1200 640`) and put all shared anchors in one `const G = {...}` table before generating geometry:
   - Environment: horizon/water Y, `ROAD_Y` (`hub.y + WHEEL_R + TIRE_HALF === ROAD_Y` so tires sit flush on ground).
   - Vehicle/rig: `REAR_HUB`, `FRONT_HUB`, `BB`, `CRANK_R`, `SADDLE`, `STEM_TOP`, `GRIP`.
   - Character: `HIP`, `SHOULDER`, `HEAD_PIVOT`, limb lengths (`THIGH`, `SHIN`, `WING_UP`, `WING_FORE`), keeping max target reach within `0.95 * (a + b)`.

## Phase 2: Real Kinematics & Layered Flat Craft
Never fake circular pedaling or walking with frozen paths or 1D bobs:
- Drive cyclic motion via `requestAnimationFrame`:
  - Circular crank pins: `BB.x + CRANK_R * Math.cos(th)`, `BB.y + CRANK_R * Math.sin(th)`.
  - **2-bone Inverse Kinematics (`solveIK`)** locking far/near legs onto pedals/ground and wing/arm onto `GRIP`.
  - Rotating spokes inside `<g transform="translate(hub.x, hub.y) rotate(deg)">` (include a small reflector/valve); scroll chain with `stroke-dashoffset` and background parallax via exact modulo tiling (`scroll * factor % period`).
- Render in strict painter's order (sky/sun -> distant parallax -> midground rails/shadow -> far leg/crank -> wheels -> frame/chain -> body/S-neck/head/eye/beak/pouch/tail -> near crank/leg -> wing -> foreground parallax + compact speed/pause HUD).
- **Silhouette & Shading**: Never bisect a light torso with a straight shoulder stroke, and never stroke stacked overlapping feathers; separate layers with clean tonal fills and offset crescent shadows.

## Phase 3: Single-Script Headless & Motion Verification
Keep ALL verification artifacts inside `.gocode/tool-outputs/screenshots/` (works in all permission modes and ignored by `list_files` / `verify_after_edit`):
1. Write **ONE reusable script** (e.g. `.gocode/tool-outputs/screenshots/check.js` via `write_file`) and run it with `node`. **Do NOT write multiple one-off `.js` scripts or complex `node -e "..."` one-liners** (nested quotes break Windows `cmd.exe`).
2. In that single `check.js` run:
   - Check SVG XML well-formedness;
   - Run Chrome/Edge `--headless=new --screenshot` once for full view (`full.png`) and once with a zoomed `<svg viewBox>` wrapper (`zoom.png`), plus a second timestamp (`--virtual-time-budget=900` or `--dump-dom`) to prove moving IK/wheel channels change with zero console errors.
3. Call `read_file` on `full.png` and `zoom.png` in parallel to inspect contact, joints, and seams.

## Phase 4: Batched Polish (Max 2 Refine Passes) & Cleanup
- Collect **all** geometric/visual issues spotted in `full.png` + `zoom.png` and fix them together in **one batched `edit_file` (`edits: [...]`)** instead of 1-tweak-per-step loops.
- Re-run the existing `check.js` and `read_file`, cap polish at **at most 2 refine rounds** once geometry/kinematics pass cleanly.
- Before concluding with `<final>`, delete temporary files created under `.gocode/tool-outputs/screenshots/` and copy the verified HTML to an external path (e.g. Desktop) if the user asked for it.
