//! Lumen patch (`native/vendor/README.md`): a window redraws only what changed.
//!
//! Upstream renders every pixel of the window each frame (on Windows only, `render::damaged`
//! redraws in place with an alpha-blended clear quad and skips frames with blurred layers or
//! backdrop blurs, which does not clear transparent windows). Here a window draws into a canvas
//! texture that keeps its pixels between frames. Each frame compares its instances with the last
//! frame's, keeping their order. The screen areas of what was added, removed or changed, and of
//! images whose atlas texels changed, are the damage: up to `MAX_RECTS` rectangles, each cleared
//! with `BlendState` = replace and redrawn under a scissor in paint order. The
//! canvas is then copied to the drawable.
//!
//! A pixel outside the damage is covered by the same instances in the same order as last frame,
//! sampling the same texels, so it would draw the same. An instance inside layers reaches the
//! screen through each one: a blurred layer spreads it by the blur's reach, a turned one turns
//! it. A backdrop blur samples what lies under it, so damage that reaches what it samples takes
//! all of it in. Only what can't be bounded draws the whole frame: compositors, native surfaces
//! and materials, effect slots and cached subtrees, which Lumen doesn't use. So do a new canvas,
//! a changed key (size, format, clear colour, blending, scale, swap chain), a glyph atlas page
//! starting over, and damage over `FULL_SHARE` of the window.
//!
//! `RUNE_PARTIAL=off` draws every frame whole; `verify` also draws each partial frame whole and
//! reports any pixel that differs (slow); `stats` prints how each second's frames were drawn.

use super::*;
use crate::pixels::ImageAtlas;

/// Damage over this share of the window redraws it whole.
const FULL_SHARE: f32 = 0.85;
/// The most rectangles a frame redraws; each redraws every instance under its scissor.
const MAX_RECTS: usize = 8;
/// Square pixels two rectangles may cover beyond their own to be drawn as one anyway.
const MERGE_SLACK: f32 = 4096.0;
/// How far ahead the comparison looks to line up an insertion or removal.
const LOOKAHEAD: usize = 24;

#[derive(Clone, Copy, PartialEq)]
enum Mode {
    On,
    Off,
    Verify,
    Stats,
}

fn mode() -> Mode {
    static MODE: std::sync::OnceLock<Mode> = std::sync::OnceLock::new();
    *MODE.get_or_init(|| match std::env::var("RUNE_PARTIAL").as_deref() {
        Ok("off") | Ok("0") => Mode::Off,
        Ok("verify") => Mode::Verify,
        Ok("stats") => Mode::Stats,
        _ => Mode::On,
    })
}

/// Why a frame draws whole.
#[derive(Clone, Copy, Debug, PartialEq)]
pub(crate) enum Whole {
    /// A new canvas, or what the pixels depend on besides the instances changed.
    Key,
    /// An effect slot or a cached subtree: pixels the instances don't describe.
    Opaque,
    /// The damage covers most of the window.
    Area,
}

/// What changed since the last frame.
#[derive(Clone, Debug, PartialEq)]
pub(crate) enum Change {
    Same,
    /// `[x0, y0, x1, y1]` in device pixels, at most `MAX_RECTS`.
    Rects(Vec<[u32; 4]>),
    Whole(Whole),
}

/// Image atlas rows written since the last upload, as `(page, y0, y1)`. Taken before
/// `Renderer::upload_images` clears them.
pub(crate) fn image_dirty(images: &ImageAtlas) -> Vec<(usize, u32, u32)> {
    images.pages.iter().enumerate().filter_map(|(i, p)| p.dirty.map(|(a, b)| (i, a, b))).collect()
}

type Edges = [f32; 4];

/// What an instance touches in its layer's frame, as `[x0, y0, x1, y1]`: the quad `base_vs`
/// rasterizes, inside its clip. A layer marker gives its element's rect (before its own turn,
/// which `to_screen` applies once from `chain`); a backdrop blur gives its own rect: what they
/// draw beyond that is found from their scopes and samples.
fn local_extent(i: &Instance) -> Option<Edges> {
    let kind = i.params[1];
    if kind == KIND_LAYER_END || kind == KIND_EFFECT {
        return None;
    }
    let e = if kind == KIND_LAYER {
        let [x, y, w, h] = i.rect;
        [x - 1.0, y - 1.0, x + w + 1.0, y + h + 1.0]
    } else {
        let (x0, y0, x1, y1) = i.damage_quad_bounds()?;
        [x0, y0, x1, y1]
    };
    let c = i.clip;
    let e = [e[0].max(c[0]) - 1.0, e[1].max(c[1]) - 1.0, e[2].min(c[2]) + 1.0, e[3].min(c[3]) + 1.0];
    (e[2] > e[0] && e[3] > e[1] && e.iter().all(|v| v.is_finite())).then_some(e)
}

fn union(a: &mut Option<Edges>, b: Edges) {
    *a = Some(match *a {
        Some(a) => [a[0].min(b[0]), a[1].min(b[1]), a[2].max(b[2]), a[3].max(b[3])],
        None => b,
    });
}

fn meets_u32(a: [u32; 4], b: [u32; 4]) -> bool {
    a[0] < b[2] && b[0] < a[2] && a[1] < b[3] && b[1] < a[3]
}

/// How a layer moves what it holds on its way to the screen.
#[derive(Clone, Copy)]
struct Scope {
    marker: usize,
    /// The blur's reach in pixels.
    reach: f32,
    turn: Option<(f32, [f32; 2])>,
    cached: bool,
}

/// `e`, in the frame of the innermost of `chain`, on the screen.
fn to_screen(mut e: Edges, chain: &[Scope]) -> Edges {
    for s in chain.iter().rev() {
        if s.reach > 0.0 {
            e = [e[0] - s.reach, e[1] - s.reach, e[2] + s.reach, e[3] + s.reach];
        }
        if let Some((angle, pivot)) = s.turn {
            e = turned_bounds(e, angle, pivot);
        }
    }
    e
}

#[derive(Clone, Copy, PartialEq)]
enum Placement { Root, Layer, Cached }

/// Where each instance lands on screen, and what each layer and backdrop blur covers.
struct Analysis {
    screen: Vec<Option<Edges>>,
    /// A marker's whole scope on screen.
    scope: Vec<Option<Edges>>,
    placement: Vec<Placement>,
    /// What each backdrop blur samples and draws.
    blurs: Vec<Edges>,
    effects: bool,
}

fn analyse(list: &[Instance]) -> Analysis {
    let n = list.len();
    let mut a = Analysis { screen: Vec::with_capacity(n), scope: vec![None; n], placement: Vec::with_capacity(n), blurs: Vec::new(), effects: false };
    let mut chain: Vec<Scope> = Vec::new();
    for (k, i) in list.iter().enumerate() {
        let kind = i.params[1];
        if kind == KIND_LAYER {
            chain.push(Scope {
                marker: k,
                reach: { let sigma = layer_blur::sigma(i.params[2]); if sigma > 0.0 { (3.0 * sigma).ceil() + 1.0 } else { 0.0 } },
                turn: (i.border[1] != 0.0).then_some((i.border[1], [i.border[2], i.border[3]])),
                cached: i.params[3] == 1.0,
            });
        }
        a.placement.push(if chain.is_empty() { Placement::Root }
            else if chain.iter().any(|s| s.cached) { Placement::Cached }
            else { Placement::Layer });
        a.effects |= kind == KIND_EFFECT;
        let e = local_extent(i).map(|e| to_screen(e, &chain));
        if kind == KIND_BACKDROP_BLUR && let Some(e) = e {
            // What the pyramid samples: generously past the blur's reach.
            let reach = (6.0 * i.params[0].max(0.0)).ceil() + 8.0;
            a.blurs.push([e[0] - reach, e[1] - reach, e[2] + reach, e[3] + reach]);
        }
        a.screen.push(e);
        if let Some(e) = e {
            for s in &chain { union(&mut a.scope[s.marker], e); }
        }
        if kind == KIND_LAYER_END {
            chain.pop();
        }
    }
    a
}

impl Analysis {
    /// Scissors stop fragment work but still run the vertex shader on every
    /// quad. Skip long runs of unrelated instances, keeping short gaps in
    /// the draw call. Never cut through a layer or a backdrop dependency.
    fn draw_ranges(&self, rect: [u32; 4], mut draw: impl FnMut(std::ops::Range<u32>)) {
        const GAP: usize = 32;
        let n = self.screen.len();
        if n < GAP || !self.blurs.is_empty() {
            draw(0..n as u32);
            return;
        }
        let [x0, y0, x1, y1] = rect.map(|v| v as f32);
        let (mut start, mut end) = (0, 0);
        for (i, (&place, &bounds)) in self.placement.iter().zip(&self.screen).enumerate() {
            if place == Placement::Root && let Some([l, t, r, b]) = bounds
                && (r <= x0 || b <= y0 || l >= x1 || t >= y1) { continue; }
            if i - end >= GAP {
                if start < end { draw(start as u32..end as u32); }
                start = i;
            }
            end = i + 1;
        }
        if start < end { draw(start as u32..end as u32); }
    }
}

fn same(a: &Instance, b: &Instance) -> bool {
    bytemuck::bytes_of(a) == bytemuck::bytes_of(b)
}

/// The instances of `a` and `b` no order-keeping alignment pairs with an identical one.
fn unmatched(a: &[Instance], b: &[Instance]) -> (Vec<usize>, Vec<usize>) {
    let (mut p, mut s) = (0, 0);
    while p < a.len().min(b.len()) && same(&a[p], &b[p]) { p += 1; }
    while s < (a.len() - p).min(b.len() - p) && same(&a[a.len() - 1 - s], &b[b.len() - 1 - s]) { s += 1; }
    let (ea, eb) = (a.len() - s, b.len() - s);
    let (mut out_a, mut out_b) = (Vec::new(), Vec::new());
    let (mut i, mut j) = (p, p);
    'walk: while i < ea && j < eb {
        if same(&a[i], &b[j]) {
            i += 1;
            j += 1;
            continue;
        }
        for k in 1..=LOOKAHEAD {
            if j + k < eb && same(&a[i], &b[j + k]) {
                out_b.extend(j..j + k);
                j += k;
                continue 'walk;
            }
            if i + k < ea && same(&a[i + k], &b[j]) {
                out_a.extend(i..i + k);
                i += k;
                continue 'walk;
            }
        }
        out_a.push(i);
        out_b.push(j);
        i += 1;
        j += 1;
    }
    out_a.extend(i..ea);
    out_b.extend(j..eb);
    (out_a, out_b)
}

fn area(r: &[u32; 4]) -> f32 {
    (r[2] - r[0]) as f32 * (r[3] - r[1]) as f32
}

fn hull(a: &[u32; 4], b: &[u32; 4]) -> [u32; 4] {
    [a[0].min(b[0]), a[1].min(b[1]), a[2].max(b[2]), a[3].max(b[3])]
}

/// `rects` as at most `MAX_RECTS`, joining the pairs whose hull wastes least, and any pair
/// whose hull wastes under `MERGE_SLACK`.
fn merge(mut rects: Vec<[u32; 4]>) -> Vec<[u32; 4]> {
    if rects.len() > 12 * MAX_RECTS {
        let all = rects.iter().skip(1).fold(rects[0], |h, r| hull(&h, r));
        return vec![all];
    }
    while rects.len() > 1 {
        let mut best = (0, 0, f32::INFINITY);
        for i in 0..rects.len() {
            for j in i + 1..rects.len() {
                let waste = area(&hull(&rects[i], &rects[j])) - area(&rects[i]) - area(&rects[j]);
                if waste < best.2 { best = (i, j, waste); }
            }
        }
        let (i, j, waste) = best;
        if rects.len() <= MAX_RECTS && waste > MERGE_SLACK { break; }
        rects[i] = hull(&rects[i], &rects[j]);
        rects.swap_remove(j);
    }
    rects
}

/// What changed from `prev` to `cur`, in a `viewport`-sized window whose image atlas rows
/// `dirty` were rewritten.
#[cfg(test)]
pub(crate) fn change(prev: &[Instance], cur: &[Instance], dirty: &[(usize, u32, u32)], viewport: (u32, u32)) -> Change {
    let (pa, ca) = (analyse(prev), analyse(cur));
    change_with(prev, &pa, cur, &ca, dirty, viewport)
}

/// Lumen patch: `change` reusing a cached `Analysis` for `prev` so each frame only analyses `cur`.
fn change_with(prev: &[Instance], pa: &Analysis, cur: &[Instance], ca: &Analysis, dirty: &[(usize, u32, u32)], viewport: (u32, u32)) -> Change {
    if pa.effects || ca.effects {
        return Change::Whole(Whole::Opaque);
    }
    let (gone, new) = unmatched(prev, cur);
    let mut damage: Vec<Edges> = Vec::new();
    for (a, changed) in [(pa, &gone), (ca, &new)] {
        for &k in changed {
            if a.placement[k] == Placement::Cached { return Change::Whole(Whole::Opaque); }
            damage.extend(a.screen[k]);
            damage.extend(a.scope[k]);
        }
    }
    // Images whose atlas rows were written: a slot reused for another image keeps its bytes.
    if !dirty.is_empty() {
        for (k, i) in cur.iter().enumerate() {
            if i.params[1] != KIND_IMAGE { continue; }
            let (page, y0, y1) = (i.params[0] as usize, i.uv[1].floor() - 1.0, (i.uv[1] + i.uv[3]).ceil() + 1.0);
            if dirty.iter().any(|&(p, a, b)| p == page && (a as f32) < y1 && (b as f32) > y0) {
                if ca.placement[k] == Placement::Cached { return Change::Whole(Whole::Opaque); }
                damage.extend(ca.screen[k]);
            }
        }
    }
    if damage.is_empty() {
        return Change::Same;
    }
    let (w, h) = (viewport.0 as f32, viewport.1 as f32);
    let clamp = |d: &Edges| -> Option<[u32; 4]> {
        let r = [d[0].floor().max(0.0), d[1].floor().max(0.0), d[2].ceil().min(w), d[3].ceil().min(h)];
        (r[2] > r[0] && r[3] > r[1]).then(|| r.map(|v| v as u32))
    };
    let mut rects: Vec<[u32; 4]> = damage.iter().filter_map(clamp).collect();
    if rects.is_empty() {
        return Change::Same;
    }
    // A backdrop blur that any final (merged) damage rectangle reaches redraws all it samples,
    // in one rectangle: its sample is taken mid-pass from what the pass has drawn so far, and
    // a multi-rect borrowed pass cannot split for a blur. Loop until merging/hulling reaches no
    // further blurs so neither `merge` nor folding can expand a rect over an unreached blur.
    let blurs: Vec<[u32; 4]> = pa.blurs.iter().chain(&ca.blurs).filter_map(clamp).collect();
    let mut taken = vec![false; blurs.len()];
    loop {
        rects = merge(rects);
        let reached: Vec<usize> = (0..blurs.len())
            .filter(|&b| !taken[b] && rects.iter().any(|r| meets_u32(*r, blurs[b])))
            .collect();
        if reached.is_empty() {
            break;
        }
        let mut all = rects[0];
        for r in rects.iter().skip(1) {
            all = hull(&all, r);
        }
        for b in reached {
            taken[b] = true;
            all = hull(&all, &blurs[b]);
        }
        rects.clear();
        rects.push(all);
    }
    if rects.iter().map(area).sum::<f32>() > FULL_SHARE * w * h {
        return Change::Whole(Whole::Area);
    }
    Change::Rects(rects)
}

/// What a frame's pixels depend on besides its instances and atlases.
#[derive(Clone, Copy, PartialEq)]
struct Key {
    size: (u32, u32),
    format: wgpu::TextureFormat,
    clear: [u32; 4],
    srgb: bool,
    scale: u32,
    glyph_resets: u64,
    swap: u64,
}

/// A window's canvas: the last frame's pixels, instances, and cached analysis.
#[derive(Default)]
pub(crate) struct Partial {
    canvas: Option<Canvas>,
    prev: Vec<Instance>,
    prev_analysis: Option<Analysis>,
    key: Option<Key>,
}

// Lumen patch: a swap chain can hand us different pixels every frame. A
// private offscreen or alpha surface already keeps them, so use it in place.
pub(crate) enum Target<'a> {
    Drawable(&'a wgpu::TextureView),
    Persistent(&'a wgpu::TextureView),
}

struct Canvas {
    view: Option<wgpu::TextureView>,
    persistent: bool,
    format: wgpu::TextureFormat,
    size: (u32, u32),
    clear: wgpu::RenderPipeline,
    clear_color: wgpu::Buffer,
    uploaded_clear: Option<[u32; 4]>,
    clear_bind: wgpu::BindGroup,
    blit: Option<(wgpu::RenderPipeline, wgpu::BindGroupLayout)>,
    blit_bind: std::cell::OnceCell<wgpu::BindGroup>,
}

/// What `Partial::draw` needs of the frame.
pub(crate) struct Frame<'a> {
    pub instances: &'a [Instance],
    pub clear: [f32; 4],
    pub srgb: bool,
    pub scale: f32,
    pub glyph_resets: u64,
    /// Swap-chain generation (`configure::generation` on Windows, 0 elsewhere): a new swap chain
    /// draws whole so its first present is never a `Present1` dirty-rect present.
    pub swap: u64,
    /// Something draws outside the instances (native surfaces, materials).
    pub outside: bool,
    pub image_dirty: &'a [(usize, u32, u32)],
}

impl<'a> Frame<'a> {
    /// Both hosts must invalidate for the same changes to GPU resources.
    pub(crate) fn new(rt: &'a crate::runtime::RuntimeCore, image_dirty: &'a [(usize, u32, u32)], swap: u64) -> Self {
        Self {
            instances: &rt.instances,
            clear: rt.clear_color(),
            srgb: rt.srgb_blend(),
            scale: rt.env.scale,
            glyph_resets: rt.text.atlas.resets(),
            swap,
            outside: !rt.surfaces.is_empty() || !rt.paint.materials().is_empty(),
            image_dirty,
        }
    }
}

impl Partial {
    /// Forgets the canvas's pixels: the next frame draws whole.
    pub(crate) fn invalidate(&mut self) {
        self.key = None;
    }

    /// Out of sight, give back the window-sized texture and the geometry it matched.
    /// Keep the pipelines so restoring the window needs no shader compilation.
    pub(crate) fn release(&mut self) {
        self.invalidate();
        self.prev = Vec::new();
        self.prev_analysis = None;
        if let Some(c) = &mut self.canvas {
            c.blit_bind.take();
            c.view = None;
        }
    }

    /// Draws the frame `renderer` prepared into the canvas, whole or only where it changed, and
    /// copies it to `target` when the target is a drawable.
    /// Returns `Some(change)` when this frame used the canvas, or `None` when the caller should
    /// draw it as before.
    #[allow(clippy::too_many_arguments)]
    pub(crate) fn draw(&mut self, device: &wgpu::Device, queue: &wgpu::Queue, renderer: &Renderer, encoder: &mut wgpu::CommandEncoder,
        target: Target<'_>, format: wgpu::TextureFormat, size: (u32, u32), f: Frame<'_>) -> Option<Change> {
        // Effect slots draw what a compositor hook paints; backdrop blurs are followed below.
        let effects = renderer.effects.iter().any(|(_, i)| i.params[1] != KIND_BACKDROP_BLUR);
        let usable = mode() != Mode::Off && !f.outside && renderer.springs.is_none() && !effects && size.0 > 0 && size.1 > 0;
        if !usable {
            self.invalidate();
            self.prev.clear();
            self.prev_analysis = None;
            return None;
        }
        let persistent = match target { Target::Persistent(view) => Some(view), Target::Drawable(_) => None };
        match self.canvas.as_mut() {
            Some(c) if c.format == format && c.persistent == persistent.is_some() => {
                if c.view.is_none() || c.size != size || persistent.is_some_and(|view| Some(view) != c.view.as_ref()) {
                    c.resize(device, size, persistent);
                    self.key = None;
                }
            }
            _ => {
                self.canvas = Some(Canvas::new(device, format, size, persistent));
                self.key = None;
            }
        }
        let key = Key {
            size, format, clear: f.clear.map(f32::to_bits), srgb: f.srgb, scale: f.scale.to_bits(), glyph_resets: f.glyph_resets, swap: f.swap,
        };
        let identical = self.key == Some(key)
            && f.image_dirty.is_empty()
            && self.prev.len() == f.instances.len()
            && bytemuck::cast_slice::<_, u8>(&self.prev) == bytemuck::cast_slice::<_, u8>(f.instances);
        let (change, next_analysis, unchanged_instances) = if self.key != Some(key) {
            (Change::Whole(Whole::Key), None, false)
        } else if identical {
            let pa = self.prev_analysis.get_or_insert_with(|| analyse(&self.prev));
            if pa.effects {
                (Change::Whole(Whole::Opaque), None, true)
            } else {
                (Change::Same, None, true)
            }
        } else {
            let pa = self.prev_analysis.get_or_insert_with(|| analyse(&self.prev));
            let ca = analyse(f.instances);
            let c = change_with(&self.prev, pa, f.instances, &ca, f.image_dirty, size);
            (c, Some(ca), false)
        };
        if mode() == Mode::Stats { stats(&change, size); }
        let canvas = self.canvas.as_mut().unwrap();
        match &change {
            Change::Same => {
                if mode() == Mode::Verify { canvas.verify(device, queue, renderer, encoder, f.clear, &[]); }
            }
            Change::Whole(_) => renderer.draw(encoder, canvas.view(), f.clear),
            Change::Rects(rects) => {
                if canvas.uploaded_clear != Some(key.clear) {
                    queue.write_buffer(&canvas.clear_color, 0, bytemuck::cast_slice(&f.clear));
                    canvas.uploaded_clear = Some(key.clear);
                }
                let analysis = next_analysis.as_ref().expect("damage is computed from this frame's geometry");
                renderer.draw_damaged(encoder, canvas.view(), rects, analysis, [size.0, size.1], &mut |pass| {
                    pass.set_pipeline(&canvas.clear);
                    pass.set_bind_group(0, &canvas.clear_bind, &[]);
                    pass.draw(0..3, 0..1);
                });
                if mode() == Mode::Verify { canvas.verify(device, queue, renderer, encoder, f.clear, rects); }
            }
        }
        if let Target::Drawable(view) = target { canvas.copy_to(device, encoder, view); }
        if !unchanged_instances {
            self.prev.clear();
            self.prev.extend_from_slice(f.instances);
            self.prev_analysis = next_analysis;
        }
        self.key = Some(key);
        Some(change)
    }
}

impl Canvas {
    fn view(&self) -> &wgpu::TextureView {
        self.view.as_ref().expect("canvas restored before drawing")
    }

    fn make_texture(device: &wgpu::Device, format: wgpu::TextureFormat, size: (u32, u32)) -> (wgpu::Texture, wgpu::TextureView) {
        let texture = device.create_texture(&wgpu::TextureDescriptor {
            label: Some("partial canvas"),
            size: wgpu::Extent3d { width: size.0, height: size.1, depth_or_array_layers: 1 },
            mip_level_count: 1,
            sample_count: 1,
            dimension: wgpu::TextureDimension::D2,
            format,
            usage: wgpu::TextureUsages::RENDER_ATTACHMENT | wgpu::TextureUsages::TEXTURE_BINDING | wgpu::TextureUsages::COPY_SRC,
            view_formats: &[],
        });
        let view = texture.create_view(&Default::default());
        (texture, view)
    }

    fn resize(&mut self, device: &wgpu::Device, size: (u32, u32), persistent: Option<&wgpu::TextureView>) {
        self.view = Some(persistent.cloned().unwrap_or_else(|| Self::make_texture(device, self.format, size).1));
        self.blit_bind.take();
        self.size = size;
    }

    fn new(device: &wgpu::Device, format: wgpu::TextureFormat, size: (u32, u32), persistent: Option<&wgpu::TextureView>) -> Canvas {
        let view = persistent.cloned().unwrap_or_else(|| Self::make_texture(device, format, size).1);
        let fullscreen = "@vertex fn vs(@builtin(vertex_index) i: u32) -> @builtin(position) vec4<f32> {
            let p = array(vec2(-1.0, -1.0), vec2(3.0, -1.0), vec2(-1.0, 3.0));
            return vec4(p[i], 0.0, 1.0);
        }";
        let shader = device.create_shader_module(wgpu::ShaderModuleDescriptor {
            label: Some("partial"),
            source: wgpu::ShaderSource::Wgsl(format!("{fullscreen}
                @group(0) @binding(0) var<uniform> colour: vec4<f32>;
                @fragment fn clear() -> @location(0) vec4<f32> {{ return colour; }}
                @group(0) @binding(0) var source: texture_2d<f32>;
                @fragment fn blit(@builtin(position) p: vec4<f32>) -> @location(0) vec4<f32> {{
                    return textureLoad(source, vec2<i32>(p.xy), 0);
                }}").into()),
        });
        let entry = |ty| wgpu::BindGroupLayoutEntry { binding: 0, visibility: wgpu::ShaderStages::FRAGMENT, ty, count: None };
        let clear_layout = device.create_bind_group_layout(&wgpu::BindGroupLayoutDescriptor {
            label: Some("partial clear"),
            entries: &[entry(wgpu::BindingType::Buffer { ty: wgpu::BufferBindingType::Uniform, has_dynamic_offset: false, min_binding_size: None })],
        });
        let blit_layout = device.create_bind_group_layout(&wgpu::BindGroupLayoutDescriptor {
            label: Some("partial blit"),
            entries: &[entry(wgpu::BindingType::Texture {
                sample_type: wgpu::TextureSampleType::Float { filterable: false },
                view_dimension: wgpu::TextureViewDimension::D2,
                multisampled: false,
            })],
        });
        let pipeline = |layout: &wgpu::BindGroupLayout, fs: &str| {
            let pl = device.create_pipeline_layout(&wgpu::PipelineLayoutDescriptor {
                label: Some("partial"), bind_group_layouts: &[Some(layout)], immediate_size: 0,
            });
            device.create_render_pipeline(&wgpu::RenderPipelineDescriptor {
                label: Some("partial"),
                layout: Some(&pl),
                vertex: wgpu::VertexState { module: &shader, entry_point: Some("vs"), compilation_options: Default::default(), buffers: &[] },
                primitive: Default::default(),
                depth_stencil: None,
                multisample: Default::default(),
                fragment: Some(wgpu::FragmentState {
                    module: &shader,
                    entry_point: Some(fs),
                    compilation_options: Default::default(),
                    targets: &[Some(wgpu::ColorTargetState { format, blend: None, write_mask: wgpu::ColorWrites::ALL })],
                }),
                multiview_mask: None,
                cache: None,
            })
        };
        let clear_color = device.create_buffer(&wgpu::BufferDescriptor {
            label: Some("partial clear"), size: 16, usage: wgpu::BufferUsages::UNIFORM | wgpu::BufferUsages::COPY_DST, mapped_at_creation: false,
        });
        let clear_bind = device.create_bind_group(&wgpu::BindGroupDescriptor {
            label: Some("partial clear"), layout: &clear_layout,
            entries: &[wgpu::BindGroupEntry { binding: 0, resource: clear_color.as_entire_binding() }],
        });
        Canvas {
            clear: pipeline(&clear_layout, "clear"),
            blit: persistent.is_none().then(|| (pipeline(&blit_layout, "blit"), blit_layout)),
            blit_bind: std::cell::OnceCell::new(),
            persistent: persistent.is_some(), view: Some(view), format, size, clear_color, uploaded_clear: None, clear_bind,
        }
    }

    /// The canvas onto the drawable: a texture copy when its texture takes one, else a draw.
    fn copy_to(&self, device: &wgpu::Device, encoder: &mut wgpu::CommandEncoder, target: &wgpu::TextureView) {
        // A copy takes the bytes as they are: formats may differ only in their sRGB view.
        let t = target.texture();
        if t.usage().contains(wgpu::TextureUsages::COPY_DST)
            && t.format().remove_srgb_suffix() == self.format.remove_srgb_suffix()
            && (t.width(), t.height()) == self.size {
            let extent = wgpu::Extent3d { width: self.size.0, height: self.size.1, depth_or_array_layers: 1 };
            encoder.copy_texture_to_texture(self.view().texture().as_image_copy(), t.as_image_copy(), extent);
            return;
        }
        let (blit, layout) = self.blit.as_ref().expect("only drawables need blits");
        let bind = self.blit_bind.get_or_init(|| device.create_bind_group(&wgpu::BindGroupDescriptor {
            label: Some("partial blit"), layout,
            entries: &[wgpu::BindGroupEntry { binding: 0, resource: wgpu::BindingResource::TextureView(self.view()) }],
        }));
        let mut pass = encoder.begin_render_pass(&wgpu::RenderPassDescriptor {
            label: Some("partial blit"),
            color_attachments: &[Some(wgpu::RenderPassColorAttachment {
                view: target, depth_slice: None, resolve_target: None,
                ops: wgpu::Operations { load: wgpu::LoadOp::Clear(wgpu::Color::TRANSPARENT), store: wgpu::StoreOp::Store },
            })],
            depth_stencil_attachment: None, timestamp_writes: None, occlusion_query_set: None, multiview_mask: None,
        });
        pass.set_pipeline(blit);
        pass.set_bind_group(0, bind, &[]);
        pass.draw(0..3, 0..1);
    }

    /// `RUNE_PARTIAL=verify`: draws the frame whole into a scratch texture and reports where it
    /// differs from the canvas.
    fn verify(&self, device: &wgpu::Device, queue: &wgpu::Queue, renderer: &Renderer, encoder: &mut wgpu::CommandEncoder, clear: [f32; 4], rect: &[[u32; 4]]) {
        let (whole_texture, whole_view) = Self::make_texture(device, self.format, self.size);
        renderer.draw(encoder, &whole_view, clear);
        let bpp = self.format.block_copy_size(None).unwrap_or(4);
        let row = (self.size.0 * bpp).div_ceil(256) * 256;
        let read = |tex: &wgpu::Texture, enc: &mut wgpu::CommandEncoder| {
            let buf = device.create_buffer(&wgpu::BufferDescriptor {
                label: None, size: (row * self.size.1) as u64, usage: wgpu::BufferUsages::COPY_DST | wgpu::BufferUsages::MAP_READ, mapped_at_creation: false,
            });
            enc.copy_texture_to_buffer(tex.as_image_copy(), wgpu::TexelCopyBufferInfo {
                buffer: &buf, layout: wgpu::TexelCopyBufferLayout { offset: 0, bytes_per_row: Some(row), rows_per_image: None },
            }, wgpu::Extent3d { width: self.size.0, height: self.size.1, depth_or_array_layers: 1 });
            buf
        };
        let (a, b) = (read(self.view().texture(), encoder), read(&whole_texture, encoder));
        // The frame's encoder submits later; read after a submission of this one's work.
        let taken = std::mem::replace(encoder, device.create_command_encoder(&Default::default()));
        renderer.submit(queue, taken);
        let map = |buf: &wgpu::Buffer| {
            buf.slice(..).map_async(wgpu::MapMode::Read, |_| {});
            rune_gpu::health::poll(device, wgpu::PollType::wait_indefinitely()).ok();
            buf.slice(..).get_mapped_range().expect("mapped range").to_vec()
        };
        let (pa, pb) = (map(&a), map(&b));
        let (mut n, mut bbox, mut max) = (0usize, [u32::MAX, u32::MAX, 0, 0], 0u8);
        for y in 0..self.size.1 {
            for x in 0..self.size.0 {
                let o = (y * row + x * bpp) as usize;
                let d = (0..bpp as usize).map(|c| pa[o + c].abs_diff(pb[o + c])).max().unwrap_or(0);
                if d > 0 {
                    n += 1;
                    max = max.max(d);
                    bbox = [bbox[0].min(x), bbox[1].min(y), bbox[2].max(x), bbox[3].max(y)];
                }
            }
        }
        if n > 0 {
            eprintln!("rune partial verify: {n} px differ (max {max}) in {bbox:?}; damage {rect:?}");
        } else {
            eprintln!("rune partial verify: ok, damage {rect:?}");
        }
    }
}

impl Renderer {
    /// Draws the prepared frame into `view` only inside `rects` (`[x0, y0, x1, y1]`), keeping
    /// what it holds elsewhere: in each, under its scissor, `clear` resets it and every instance
    /// draws in order. A backdrop blur splits the pass to sample what it drew so far, which
    /// needs the pass owned; `change` folds damage into a single rectangle whenever any merged
    /// rectangle reaches a blur, and multi-rect passes otherwise rely on `Renderer::draw_backdrop_blur`
    /// returning early when the active scissor misses the blur.
    fn draw_damaged(&self, encoder: &mut wgpu::CommandEncoder, view: &wgpu::TextureView, rects: &[[u32; 4]], analysis: &Analysis, size: [u32; 2],
        clear: &mut dyn FnMut(&mut wgpu::RenderPass<'_>)) {
        self.encode_layers_timed(encoder, None, &mut |_, _| {});
        let mut pass = encoder.begin_render_pass(&wgpu::RenderPassDescriptor {
            label: Some("frame (damage)"),
            color_attachments: &[Some(wgpu::RenderPassColorAttachment {
                view, depth_slice: None, resolve_target: None,
                ops: wgpu::Operations { load: wgpu::LoadOp::Load, store: wgpu::StoreOp::Store },
            })],
            depth_stencil_attachment: None, timestamp_writes: None, occlusion_query_set: None, multiview_mask: None,
        });
        let bound = |r: &[u32; 4]| [r[0], r[1], r[2] - r[0], r[3] - r[1]];
        if self.count > 0 {
            self.submit_uploads();
            self.validate_layer_range(&(0..self.count));
        }
        if self.has_backdrop_blur() && let [rect] = rects {
            let b = bound(rect);
            pass.set_scissor_rect(b[0], b[1], b[2], b[3]);
            clear(&mut pass);
            if self.count == 0 { return; }
            let pass = pass.forget_lifetime();
            let mut active = pass::ActivePass::owned(pass, encoder, view).bounded(b);
            active.set_scissor(None, size);
            self.draw_layer_range(&mut active, self.format, 0..self.count, None, &mut |_, _| {});
            return;
        }
        for rect in rects {
            let b = bound(rect);
            pass.set_scissor_rect(b[0], b[1], b[2], b[3]);
            clear(&mut pass);
            if self.count == 0 { continue; }
            let mut active = pass::ActivePass::borrowed(&mut pass).bounded(b);
            active.set_scissor(None, size);
            analysis.draw_ranges(*rect, |range| {
                self.draw_layer_range(&mut active, self.format, range, None, &mut |_, _| {});
            });
        }
    }
}

/// `RUNE_PARTIAL=stats`: each second, how its frames were drawn and how much they redrew.
fn stats(change: &Change, size: (u32, u32)) {
    use std::cell::RefCell;
    #[derive(Default)]
    struct S { since: Option<std::time::Instant>, same: u32, rects: u32, key: u32, opaque: u32, whole_area: u32, drawn: f64, n_rects: u32 }
    thread_local! { static ST: RefCell<S> = RefCell::new(S::default()); }
    let window = size.0 as f64 * size.1 as f64;
    ST.with(|st| {
        let s = &mut *st.borrow_mut();
        let since = *s.since.get_or_insert_with(std::time::Instant::now);
        match change {
            Change::Same => s.same += 1,
            Change::Rects(r) => {
                s.rects += 1;
                s.n_rects += r.len() as u32;
                s.drawn += r.iter().map(|r| area(r) as f64).sum::<f64>() / window;
            }
            Change::Whole(w) => {
                s.drawn += 1.0;
                match w { Whole::Key => s.key += 1, Whole::Opaque => s.opaque += 1, Whole::Area => s.whole_area += 1 }
            }
        }
        if since.elapsed().as_secs_f64() >= 1.0 {
            let frames = s.same + s.rects + s.key + s.opaque + s.whole_area;
            eprintln!("rune partial: {frames} frames: {} unchanged, {} partial ({:.1} rects each), whole: {} key, {} opaque, {} area; \
                redrew {:.1} windows' worth", s.same, s.rects, s.n_rects as f64 / s.rects.max(1) as f64, s.key, s.opaque, s.whole_area, s.drawn);
            *s = S { since: Some(std::time::Instant::now()), ..Default::default() };
        }
    });
}

#[cfg(test)]
mod tests {
    use super::*;

    fn rect(x: f32, y: f32, w: f32, h: f32) -> Instance {
        Instance { rect: [x, y, w, h], clip: NO_CLIP, fill: [1.0; 4], ..bytemuck::Zeroable::zeroed() }
    }

    #[test]
    #[cfg(not(target_arch = "wasm32"))]
    fn a_released_canvas_restores_whole_before_reusing_pixels() {
        if mode() == Mode::Off { return; }
        let gpu = Gpu::headless();
        let (device, queue) = (&gpu.device, &gpu.queue);
        let mut renderer = Renderer::new(device, OFFSCREEN_FORMAT);
        let mut text = crate::text::TextSystem::new(&[], ("Inter", "Inter"));
        let target = Offscreen::new(device, 64, 64);
        let mut partial = Partial::default();
        let mut paint = |partial: &mut Partial, x, clear| {
            let instances = [rect(x, 10.0, 4.0, 4.0)];
            renderer.prepare_ui(device, queue, &mut text.atlas, &instances, (64, 64));
            let frame = Frame { instances: &instances, clear, srgb: renderer.srgb_blend(), scale: 1.0,
                glyph_resets: 0, swap: 0, outside: false, image_dirty: &[] };
            let mut encoder = device.create_command_encoder(&Default::default());
            let change = partial.draw(device, queue, &renderer, &mut encoder, Target::Drawable(&target.view),
                OFFSCREEN_FORMAT, (64, 64), frame).unwrap();
            target.copy(&mut encoder);
            renderer.submit(queue, encoder);
            (change, target.read(device))
        };
        let clear = [0.0; 4];
        assert_eq!(paint(&mut partial, 10.0, clear).0, Change::Whole(Whole::Key));
        let (change, pixels) = paint(&mut partial, 12.0, clear);
        assert!(matches!(change, Change::Rects(_)));
        assert_eq!(paint(&mut partial, 12.0, clear).0, Change::Same);
        partial.release();
        let canvas = partial.canvas.as_ref().unwrap();
        assert!(canvas.view.is_none() && canvas.blit_bind.get().is_none());
        assert!(partial.prev.capacity() == 0 && partial.prev_analysis.is_none());
        assert_eq!(paint(&mut partial, 12.0, clear), (Change::Whole(Whole::Key), pixels));
        let red = [1.0, 0.0, 0.0, 1.0];
        let full = paint(&mut partial, 10.0, red).1;
        paint(&mut partial, 14.0, red);
        assert_eq!(paint(&mut partial, 10.0, red).1, full);
    }

    #[test]
    fn damage_skips_unrelated_batches_in_order_but_never_splits_a_layer() {
        let outside = rect(350.0, 350.0, 12.0, 12.0);
        let inside = rect(18.0, 18.0, 2.0, 2.0);
        let mut list = vec![outside; 400];
        list[80] = inside;
        list[88] = inside;
        list[160].params[1] = KIND_LAYER;
        list[240].params[1] = KIND_LAYER_END;
        list[330] = inside;
        let ranges = |list: &[Instance]| {
            let mut out = Vec::new();
            analyse(list).draw_ranges([10, 10, 32, 32], |r| out.push(r));
            out
        };
        assert_eq!(ranges(&list), vec![80..89, 160..241, 330..331]);
        list[385].params[1] = KIND_BACKDROP_BLUR;
        assert_eq!(ranges(&list), vec![0..400]);
        assert!(ranges(&vec![outside; 100]).is_empty());
    }

    #[test]
    fn an_inserted_instance_damages_only_its_extent() {
        let a: Vec<_> = (0..50).map(|k| rect(k as f32 * 10.0, 0.0, 8.0, 8.0)).collect();
        let mut b = a.clone();
        b.insert(25, rect(500.0, 300.0, 20.0, 20.0));
        assert_eq!(change(&a, &b, &[], (1000, 800)), Change::Rects(vec![[498, 298, 522, 322]]));
        assert_eq!(change(&a, &a, &[], (1000, 800)), Change::Same);
    }

    #[test]
    fn a_layer_marker_change_damages_its_whole_scope() {
        let mut marker = Instance::begin_layer([100.0, 100.0, 50.0, 50.0], NO_CLIP, Default::default());
        let a = vec![marker, rect(100.0, 100.0, 50.0, 50.0), rect(160.0, 100.0, 10.0, 10.0), Instance::end_layer()];
        marker.fill[3] = 0.5;
        let b = vec![marker, a[1], a[2], a[3]];
        assert_eq!(change(&a, &b, &[], (1000, 800)), Change::Rects(vec![[98, 98, 172, 152]]));
    }

    #[test]
    fn far_apart_changes_redraw_apart() {
        let a = vec![rect(10.0, 10.0, 20.0, 20.0), rect(900.0, 700.0, 30.0, 10.0)];
        let mut b = a.clone();
        b[0].fill[0] = 0.5;
        b[1].fill[0] = 0.5;
        assert_eq!(change(&a, &b, &[], (1000, 800)), Change::Rects(vec![[8, 8, 32, 32], [898, 698, 932, 712]]));
    }

    #[test]
    fn a_change_inside_a_turned_layer_lands_turned() {
        let marker = Instance::begin_layer([100.0, 100.0, 40.0, 10.0], NO_CLIP, Default::default()).turned(std::f32::consts::FRAC_PI_2, [120.0, 105.0]);
        let a = vec![marker, rect(100.0, 100.0, 40.0, 10.0), Instance::end_layer()];
        let mut b = a.clone();
        b[1].fill[0] = 0.5;
        // 40 x 10 turned a quarter about its centre stands 10 x 40.
        let Change::Rects(r) = change(&a, &b, &[], (1000, 800)) else { panic!() };
        assert_eq!(r.len(), 1);
        let [x0, y0, x1, y1] = r[0];
        assert!(x0 <= 113 && x1 >= 127 && y0 <= 83 && y1 >= 127 && x1 - x0 < 20, "{r:?}");
    }

    #[test]
    fn rewritten_image_rows_damage_the_images_on_them() {
        let mut img = rect(10.0, 10.0, 40.0, 40.0);
        img.params = [1.0, KIND_IMAGE, 0.0, 1.0];
        img.uv = [0.0, 200.0, 40.0, 40.0];
        let list = vec![img];
        assert_eq!(change(&list, &list, &[(1, 0, 100)], (1000, 800)), Change::Same);
        assert_eq!(change(&list, &list, &[(1, 220, 230)], (1000, 800)), Change::Rects(vec![[8, 8, 52, 52]]));
    }

    #[test]
    fn merged_hull_reaching_a_backdrop_blur_folds_blur_into_single_rect() {
        // Two thin rects straddling a backdrop blur: neither touches the blur directly,
        // but their merged hull (waste under MERGE_SLACK) crosses the blur's sampling region.
        let mut blur = rect(200.0, 200.0, 20.0, 20.0);
        blur.params = [2.0, KIND_BACKDROP_BLUR, 0.0, 1.0];
        let a = vec![rect(150.0, 205.0, 10.0, 10.0), rect(260.0, 205.0, 10.0, 10.0), blur];
        let mut b = a.clone();
        b[0].fill[0] = 0.5;
        b[1].fill[0] = 0.5;
        let Change::Rects(rects) = change(&a, &b, &[], (1000, 800)) else { panic!() };
        assert_eq!(rects.len(), 1, "merged hull over a blur must draw as one owned-pass rect: {rects:?}");
        // Must include the blur's sampling reach (~20 px around [200..220]).
        let [x0, y0, x1, y1] = rects[0];
        assert!(x0 <= 148 && x1 >= 272 && y0 <= 180 && y1 >= 240, "{rects:?}");
    }
}
