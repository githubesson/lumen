//! A decoded stream on its way to the output: its channels mapped to the
//! output's and its rate converted (rubato's FFT resampler, which suits
//! the fixed integer ratios of audio rates), as a browser does for any
//! source whose rate isn't the device's.

use rubato::{FftFixedIn, Resampler as _};

use super::OutFormat;

/// Channel mapping, then resampling, for one source format.
pub struct Pipeline {
    src_channels: usize,
    src_rate: u32,
    out: OutFormat,
    mapped: Vec<f32>,
    resampler: Option<Resampler>,
    buf: Vec<f32>,
}

impl Pipeline {
    pub fn new(src_rate: u32, src_channels: usize, out: OutFormat) -> Pipeline {
        let resampler = (src_rate != out.rate).then(|| Resampler::new(src_rate, out.rate, out.channels));
        Pipeline { src_channels: src_channels.max(1), src_rate, out, mapped: Vec::new(), resampler, buf: Vec::new() }
    }

    pub fn matches(&self, src_rate: u32, src_channels: usize, out: OutFormat) -> bool {
        self.src_rate == src_rate && self.src_channels == src_channels.max(1) && self.out == out
    }

    /// Convert interleaved source samples; the output is interleaved at the
    /// output format. Samples that need neither step come back as they are.
    pub fn process<'a>(&'a mut self, input: &'a [f32]) -> &'a [f32] {
        let mapped = if self.src_channels == self.out.channels {
            // Whole frames, as `map_channels` keeps.
            &input[..input.len() / self.src_channels * self.src_channels]
        } else {
            map_channels(input, self.src_channels, self.out.channels, &mut self.mapped);
            &self.mapped
        };
        match &mut self.resampler {
            None => mapped,
            Some(r) => {
                self.buf.clear();
                r.push(mapped, &mut self.buf);
                &self.buf
            }
        }
    }

    /// The resampler's tail, at the end of the stream.
    pub fn flush(&mut self) -> &[f32] {
        self.buf.clear();
        if let Some(r) = &mut self.resampler {
            r.flush(&mut self.buf);
        }
        &self.buf
    }
}

/// `input` (interleaved, `from` channels) as `to` channels. Mono plays on
/// both front speakers; surround folds down to stereo (ITU, LFE dropped).
pub fn map_channels(input: &[f32], from: usize, to: usize, out: &mut Vec<f32>) {
    out.clear();
    let frames = input.len() / from;
    out.reserve(frames * to);
    if from == to {
        out.extend_from_slice(&input[..frames * from]);
        return;
    }
    const H: f32 = std::f32::consts::FRAC_1_SQRT_2;
    for f in input.chunks_exact(from) {
        match (from, to) {
            (1, _) => {
                out.push(f[0]);
                if to > 1 {
                    out.push(f[0]);
                }
                out.extend(std::iter::repeat_n(0.0, to.saturating_sub(2)));
            }
            (2, 1) => out.push((f[0] + f[1]) * 0.5),
            (_, 1) => out.push(f.iter().sum::<f32>() / from as f32),
            (_, 2) => {
                // FL FR FC LFE BL BR (SL SR): the WAV/FLAC order.
                let c = f.get(2).copied().unwrap_or(0.0);
                let (bl, br) = (f.get(4).copied().unwrap_or(0.0), f.get(5).copied().unwrap_or(0.0));
                let (sl, sr) = (f.get(6).copied().unwrap_or(0.0), f.get(7).copied().unwrap_or(0.0));
                let norm = 1.0 / (1.0 + H + H);
                out.push((f[0] + H * c + H * (bl + sl)) * norm);
                out.push((f[1] + H * c + H * (br + sr)) * norm);
            }
            _ => {
                // More speakers than the source has: the source's channels
                // in order, silence on the rest.
                for i in 0..to {
                    out.push(f.get(i).copied().unwrap_or(0.0));
                }
            }
        }
    }
}

/// A streaming wrapper over rubato: any number of frames in, the matching
/// frames out, with the resampler's delay removed and its tail flushed.
pub struct Resampler {
    inner: FftFixedIn<f32>,
    channels: usize,
    pending: Vec<Vec<f32>>,
    filled: usize,
    out: Vec<Vec<f32>>,
    /// Leading frames still to drop (the filter's delay).
    delay: usize,
    in_frames: u64,
    out_frames: u64,
    ratio: f64,
}

impl Resampler {
    pub fn new(from: u32, to: u32, channels: usize) -> Resampler {
        let inner = FftFixedIn::<f32>::new(from as usize, to as usize, 1024, 2, channels).expect("valid sample rates");
        let delay = inner.output_delay();
        let pending = vec![vec![0.0; inner.input_frames_next()]; channels];
        let out = vec![vec![0.0; inner.output_frames_max()]; channels];
        Resampler {
            inner,
            channels,
            pending,
            filled: 0,
            out,
            delay,
            in_frames: 0,
            out_frames: 0,
            ratio: to as f64 / from as f64,
        }
    }

    pub fn push(&mut self, interleaved: &[f32], dst: &mut Vec<f32>) {
        // Fill exactly one FFT block at a time. A large decoder packet
        // never grows the channel buffers or shifts a leftover tail.
        let frames = interleaved.len() / self.channels;
        let mut input = &interleaved[..frames * self.channels];
        let block = self.pending[0].len();
        self.in_frames += frames as u64;
        while !input.is_empty() {
            let n = (block - self.filled).min(input.len() / self.channels);
            let (part, rest) = input.split_at(n * self.channels);
            let range = self.filled..self.filled + n;
            match &mut self.pending[..] {
                [mono] => mono[range].copy_from_slice(part),
                [left, right] => {
                    let l = &mut left[range.clone()];
                    let r = &mut right[range];
                    for (i, &[a, b]) in part.as_chunks::<2>().0.iter().enumerate() {
                        l[i] = a;
                        r[i] = b;
                    }
                }
                planes => {
                    for (frame, i) in part.chunks_exact(self.channels).zip(range) {
                        for (plane, s) in planes.iter_mut().zip(frame) {
                            plane[i] = *s;
                        }
                    }
                }
            }
            self.filled += n;
            input = rest;
            if self.filled == block && !self.process_block(dst, u64::MAX) { break; }
        }
    }

    fn process_block(&mut self, dst: &mut Vec<f32>, limit: u64) -> bool {
        // FftFixedIn consumes exactly input_frames_next() every call.
        self.filled = 0;
        let Ok((used, written)) = self.inner.process_into_buffer(&self.pending, &mut self.out, None) else { return false };
        debug_assert_eq!(used, self.pending[0].len());
        self.emit(written, dst, limit);
        true
    }

    pub fn flush(&mut self, dst: &mut Vec<f32>) {
        let expected = (self.in_frames as f64 * self.ratio).round() as u64;
        for _ in 0..64 {
            if self.out_frames >= expected { break; }
            for plane in &mut self.pending { plane[self.filled..].fill(0.0); }
            if !self.process_block(dst, expected) { break; }
        }
        self.filled = 0;
    }

    fn emit(&mut self, written: usize, dst: &mut Vec<f32>, limit: u64) {
        let skip = self.delay.min(written);
        self.delay -= skip;
        let room = limit.saturating_sub(self.out_frames) as usize;
        let take = (written - skip).min(room);
        let range = skip..skip + take;
        match &self.out[..] {
            [mono] => dst.extend_from_slice(&mono[range]),
            [left, right] => {
                let start = dst.len();
                dst.resize(start + take * 2, 0.0);
                for (stereo, i) in dst[start..].as_chunks_mut::<2>().0.iter_mut().zip(range) {
                    *stereo = [left[i], right[i]];
                }
            }
            planes => {
                dst.reserve(take * self.channels);
                for i in range {
                    for plane in planes { dst.push(plane[i]); }
                }
            }
        }
        self.out_frames += take as u64;
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn resampling_is_independent_of_packet_sizes_and_flush_is_idempotent() {
        for (from, to, ch) in [(48_000, 44_100, 1), (44_100, 48_000, 2), (96_000, 44_100, 6)] {
            let samples: Vec<_> = (0..ch * 10_771).map(|i| (i % 317) as f32 / 317.0).collect();
            let render = |size| {
                let mut r = Resampler::new(from, to, ch);
                let mut out = vec![];
                for chunk in samples.chunks(size * ch) { r.push(chunk, &mut out); }
                r.flush(&mut out);
                let n = out.len();
                r.flush(&mut out);
                assert_eq!(n, out.len());
                assert_eq!(n, (10_771. * to as f64 / from as f64).round() as usize * ch);
                assert!(r.pending.iter().all(|p| p.len() == 1024));
                out
            };
            assert_eq!(render(137), render(10_771));
        }
    }

    #[test]
    fn maps_channels() {
        let mut out = Vec::new();
        map_channels(&[0.5, -0.5], 1, 2, &mut out);
        assert_eq!(out, [0.5, 0.5, -0.5, -0.5]);
        map_channels(&[1.0, 0.0], 2, 1, &mut out);
        assert_eq!(out, [0.5]);
        map_channels(&[0.1, 0.2], 2, 4, &mut out);
        assert_eq!(out, [0.1, 0.2, 0.0, 0.0]);
        map_channels(&[1.0, 1.0, 0.0, 9.0, 0.0, 0.0], 6, 2, &mut out);
        let n = 1.0 / (1.0 + std::f32::consts::SQRT_2);
        assert!((out[0] - n).abs() < 1e-6 && (out[1] - n).abs() < 1e-6, "LFE is dropped");
    }

    /// A sine resampled from 44.1 to 48 kHz keeps its length, pitch and level.
    #[test]
    fn resamples_without_losing_or_shifting_audio() {
        let (from, to, hz) = (44_100u32, 48_000u32, 1000.0f64);
        let frames = 44_100 * 2 + 123;
        let input: Vec<f32> = (0..frames)
            .flat_map(|i| {
                let s = (2.0 * std::f64::consts::PI * hz * i as f64 / from as f64).sin() as f32 * 0.5;
                [s, -s]
            })
            .collect();
        let mut r = Resampler::new(from, to, 2);
        let mut out = Vec::new();
        for chunk in input.chunks(2 * 777) {
            r.push(chunk, &mut out);
        }
        r.flush(&mut out);
        let expected = (frames as f64 * to as f64 / from as f64).round() as usize;
        assert_eq!(out.len() / 2, expected);
        // In phase with the ideal output (the filter's delay is gone), away from the edges.
        for i in (2000..expected - 2000).step_by(997) {
            let ideal = (2.0 * std::f64::consts::PI * hz * i as f64 / to as f64).sin() as f32 * 0.5;
            assert!((out[i * 2] - ideal).abs() < 0.01, "frame {i}: {} vs {ideal}", out[i * 2]);
            assert!((out[i * 2 + 1] + ideal).abs() < 0.01);
        }
    }
}
