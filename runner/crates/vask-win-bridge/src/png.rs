//! Pure-Rust PNG encoder (RGB + zlib stored/fixed-Huffman DEFLATE), box downscaler, and Base64.

use std::cmp::{max, min};

pub const DEFAULT_MAX_PNG_BYTES: usize = 20 * 1024;
pub const HARD_MAX_PNG_BYTES: usize = 24 * 1024;
pub const DEFAULT_MAX_DIMENSION: u32 = 1024;

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct EncodedPng {
    pub width: u32,
    pub height: u32,
    pub original_width: u32,
    pub original_height: u32,
    pub bytes: Vec<u8>,
}

/// Encodes an RGBA8 buffer into a PNG capped at `max_bytes`, iteratively downscaling if necessary.
pub fn encode_rgba_png_bounded(
    width: u32,
    height: u32,
    rgba: &[u8],
    max_width: u32,
    max_height: u32,
    max_bytes: usize,
) -> Result<EncodedPng, String> {
    if width == 0 || height == 0 {
        return Err("image dimensions must be non-zero".to_string());
    }
    let expected = (width as usize)
        .checked_mul(height as usize)
        .and_then(|n| n.checked_mul(4))
        .ok_or_else(|| "image dimensions overflow".to_string())?;
    if rgba.len() < expected {
        return Err(format!(
            "rgba buffer too small: got {} bytes, need {expected}",
            rgba.len()
        ));
    }

    let cap_bytes = max_bytes.clamp(2048, HARD_MAX_PNG_BYTES);
    let cap_w = max_width.clamp(64, DEFAULT_MAX_DIMENSION);
    let cap_h = max_height.clamp(64, DEFAULT_MAX_DIMENSION);

    let (mut cur_w, mut cur_h, mut cur_buf) =
        fit_within_box(width, height, &rgba[..expected], cap_w, cap_h);

    for _ in 0..16 {
        let encoded = encode_rgb_png(cur_w, cur_h, &cur_buf)?;
        if encoded.len() <= cap_bytes {
            return Ok(EncodedPng {
                width: cur_w,
                height: cur_h,
                original_width: width,
                original_height: height,
                bytes: encoded,
            });
        }
        if cur_w <= 64 && cur_h <= 64 {
            return Err(format!(
                "unable to fit PNG within {cap_bytes} byte budget even at {cur_w}x{cur_h} ({} bytes)",
                encoded.len()
            ));
        }
        let scale_dim = |d: u32| -> u32 {
            if d <= 64 {
                max(1, (d * 3) / 4)
            } else {
                max(64, (d * 3) / 4)
            }
        };
        let mut nw = scale_dim(cur_w);
        let mut nh = scale_dim(cur_h);
        if nw == cur_w && cur_w > 1 {
            nw = max(1, cur_w / 2);
        }
        if nh == cur_h && cur_h > 1 {
            nh = max(1, cur_h / 2);
        }
        cur_buf = downscale_rgba(cur_w, cur_h, &cur_buf, nw, nh);
        cur_w = nw;
        cur_h = nh;
    }

    Err(format!(
        "unable to fit PNG within {cap_bytes} byte budget after downscaling"
    ))
}

fn fit_within_box(
    width: u32,
    height: u32,
    rgba: &[u8],
    max_w: u32,
    max_h: u32,
) -> (u32, u32, Vec<u8>) {
    if width <= max_w && height <= max_h {
        return (width, height, rgba.to_vec());
    }
    let scale_w = f64::from(max_w) / f64::from(width);
    let scale_h = f64::from(max_h) / f64::from(height);
    let scale = scale_w.min(scale_h);
    let dst_w = ((f64::from(width) * scale).round() as u32).clamp(1, max_w);
    let dst_h = ((f64::from(height) * scale).round() as u32).clamp(1, max_h);
    (
        dst_w,
        dst_h,
        downscale_rgba(width, height, rgba, dst_w, dst_h),
    )
}

/// Area-averaging box downscaler for RGBA8 buffers.
pub fn downscale_rgba(src_w: u32, src_h: u32, src: &[u8], dst_w: u32, dst_h: u32) -> Vec<u8> {
    let mut out = vec![0u8; (dst_w as usize) * (dst_h as usize) * 4];
    for dy in 0..dst_h {
        let sy0 = (u64::from(dy) * u64::from(src_h) / u64::from(dst_h)) as u32;
        let sy1 = max(
            u64::from(sy0) + 1,
            (u64::from(dy) + 1) * u64::from(src_h) / u64::from(dst_h),
        )
        .min(u64::from(src_h)) as u32;
        for dx in 0..dst_w {
            let sx0 = (u64::from(dx) * u64::from(src_w) / u64::from(dst_w)) as u32;
            let sx1 = max(
                u64::from(sx0) + 1,
                (u64::from(dx) + 1) * u64::from(src_w) / u64::from(dst_w),
            )
            .min(u64::from(src_w)) as u32;

            let (mut r, mut g, mut b, mut a, mut count) = (0u64, 0u64, 0u64, 0u64, 0u64);
            for sy in sy0..sy1 {
                for sx in sx0..sx1 {
                    let idx = ((sy as usize) * (src_w as usize) + (sx as usize)) * 4;
                    r += u64::from(src[idx]);
                    g += u64::from(src[idx + 1]);
                    b += u64::from(src[idx + 2]);
                    a += u64::from(src[idx + 3]);
                    count += 1;
                }
            }
            let out_idx = ((dy as usize) * (dst_w as usize) + (dx as usize)) * 4;
            let c = max(1, count);
            out[out_idx] = (r / c) as u8;
            out[out_idx + 1] = (g / c) as u8;
            out[out_idx + 2] = (b / c) as u8;
            out[out_idx + 3] = (a / c) as u8;
        }
    }
    out
}

/// Encodes an RGBA8 buffer as a 24-bit RGB PNG using Sub scanline filtering and fixed-Huffman DEFLATE.
pub fn encode_rgb_png(width: u32, height: u32, rgba: &[u8]) -> Result<Vec<u8>, String> {
    let row_bytes = (width as usize) * 3;
    let mut raw_scanlines = Vec::with_capacity((row_bytes + 1) * (height as usize));

    for y in 0..(height as usize) {
        // Sub filter (type 1) significantly improves LZ77 compression on UI solid fills.
        raw_scanlines.push(1u8);
        let row_offset = y * (width as usize) * 4;
        for x in 0..(width as usize) {
            let p = row_offset + x * 4;
            if x == 0 {
                raw_scanlines.push(rgba[p]);
                raw_scanlines.push(rgba[p + 1]);
                raw_scanlines.push(rgba[p + 2]);
            } else {
                let prev = row_offset + (x - 1) * 4;
                raw_scanlines.push(rgba[p].wrapping_sub(rgba[prev]));
                raw_scanlines.push(rgba[p + 1].wrapping_sub(rgba[prev + 1]));
                raw_scanlines.push(rgba[p + 2].wrapping_sub(rgba[prev + 2]));
            }
        }
    }

    let compressed = deflate_zlib_fixed_huffman(&raw_scanlines);

    let mut png = Vec::with_capacity(64 + compressed.len());
    png.extend_from_slice(b"\x89PNG\r\n\x1a\n");

    let mut ihdr = [0u8; 13];
    ihdr[0..4].copy_from_slice(&width.to_be_bytes());
    ihdr[4..8].copy_from_slice(&height.to_be_bytes());
    ihdr[8] = 8; // bit depth
    ihdr[9] = 2; // color type: RGB
    ihdr[10] = 0; // compression: deflate
    ihdr[11] = 0; // filter: adaptive
    ihdr[12] = 0; // interlace: none
    write_png_chunk(&mut png, b"IHDR", &ihdr);
    write_png_chunk(&mut png, b"IDAT", &compressed);
    write_png_chunk(&mut png, b"IEND", &[]);
    Ok(png)
}

fn write_png_chunk(out: &mut Vec<u8>, tag: &[u8; 4], data: &[u8]) {
    out.extend_from_slice(&(data.len() as u32).to_be_bytes());
    out.extend_from_slice(tag);
    out.extend_from_slice(data);
    let mut crc_input = Vec::with_capacity(4 + data.len());
    crc_input.extend_from_slice(tag);
    crc_input.extend_from_slice(data);
    out.extend_from_slice(&crc32(&crc_input).to_be_bytes());
}

fn crc32(data: &[u8]) -> u32 {
    let mut crc = 0xffff_ffffu32;
    for &b in data {
        crc ^= u32::from(b);
        for _ in 0..8 {
            let mask = (crc & 1).wrapping_neg();
            crc = (crc >> 1) ^ (0xedb8_8320 & mask);
        }
    }
    !crc
}

fn adler32(data: &[u8]) -> u32 {
    const MOD_ADLER: u32 = 65521;
    let mut s1 = 1u32;
    let mut s2 = 0u32;
    for &b in data {
        s1 = (s1 + u32::from(b)) % MOD_ADLER;
        s2 = (s2 + s1) % MOD_ADLER;
    }
    (s2 << 16) | s1
}

/// Pure-Rust zlib stream wrapping a single fixed-Huffman DEFLATE block (RFC 1951 section 3.2.6)
/// with a fast hash-indexed LZ77 match finder.
fn deflate_zlib_fixed_huffman(input: &[u8]) -> Vec<u8> {
    let mut out = Vec::with_capacity(input.len() / 2 + 16);
    // Zlib header: CM=8 (DEFLATE), CINFO=7 (32K window), FCHECK bits -> 0x78 0x9C
    out.push(0x78);
    out.push(0x9c);

    let mut bw = BitWriter::new(&mut out);
    bw.write_bits_lsb(1, 1); // BFINAL = 1
    bw.write_bits_lsb(1, 2); // BTYPE = 01 (fixed Huffman)

    const HASH_BITS: usize = 14;
    const HASH_SIZE: usize = 1 << HASH_BITS;
    let mut head = vec![u32::MAX; HASH_SIZE];
    let mut i = 0usize;

    while i < input.len() {
        let mut best_len = 0usize;
        let mut best_dist = 0usize;

        if i + 3 <= input.len() {
            let h = hash3(&input[i..i + 3]) & (HASH_SIZE - 1);
            let prev = head[h];
            head[h] = i as u32;

            if prev != u32::MAX {
                let p = prev as usize;
                let dist = i - p;
                if dist > 0 && dist <= 32768 {
                    let max_m = min(258, input.len() - i);
                    let mut m = 0usize;
                    while m < max_m && input[p + m] == input[i + m] {
                        m += 1;
                    }
                    if m >= 3 {
                        best_len = m;
                        best_dist = dist;
                    }
                }
            }
        }

        if best_len >= 3 {
            emit_fixed_length(&mut bw, best_len);
            emit_fixed_distance(&mut bw, best_dist);
            let end = min(i + best_len, input.len());
            let mut k = i + 1;
            while k + 3 <= end {
                let h = hash3(&input[k..k + 3]) & (HASH_SIZE - 1);
                head[h] = k as u32;
                k += 1;
            }
            i += best_len;
        } else {
            emit_fixed_literal(&mut bw, input[i]);
            i += 1;
        }
    }

    // End-of-block symbol (256): 7-bit code 0000000
    bw.write_bits_msb(0, 7);
    bw.finish();

    out.extend_from_slice(&adler32(input).to_be_bytes());
    out
}

#[inline]
fn hash3(b: &[u8]) -> usize {
    let v = (usize::from(b[0]) << 16) | (usize::from(b[1]) << 8) | usize::from(b[2]);
    v.wrapping_mul(0x1e35_a7bd) >> (32 - 14)
}

fn emit_fixed_literal(bw: &mut BitWriter<'_>, byte: u8) {
    let sym = u32::from(byte);
    if sym <= 143 {
        bw.write_bits_msb(0b0011_0000 + sym, 8);
    } else {
        bw.write_bits_msb(0b1_1001_0000 + (sym - 144), 9);
    }
}

fn emit_fixed_length(bw: &mut BitWriter<'_>, len: usize) {
    // RFC 1951 section 3.2.5 length table
    const LEN_BASE: [usize; 29] = [
        3, 4, 5, 6, 7, 8, 9, 10, 11, 13, 15, 17, 19, 23, 27, 31, 35, 43, 51, 59, 67, 83, 99, 115,
        131, 163, 195, 227, 258,
    ];
    const LEN_EXTRA: [u8; 29] = [
        0, 0, 0, 0, 0, 0, 0, 0, 1, 1, 1, 1, 2, 2, 2, 2, 3, 3, 3, 3, 4, 4, 4, 4, 5, 5, 5, 5, 0,
    ];
    let idx = LEN_BASE.iter().rposition(|&base| len >= base).unwrap_or(0);
    let sym = 257 + idx as u32;
    if sym <= 279 {
        bw.write_bits_msb(sym - 256, 7);
    } else {
        bw.write_bits_msb(0b1100_0000 + (sym - 280), 8);
    }
    let extra = LEN_EXTRA[idx];
    if extra > 0 {
        bw.write_bits_lsb((len - LEN_BASE[idx]) as u32, extra);
    }
}

fn emit_fixed_distance(bw: &mut BitWriter<'_>, dist: usize) {
    const DIST_BASE: [usize; 30] = [
        1, 2, 3, 4, 5, 7, 9, 13, 17, 25, 33, 49, 65, 97, 129, 193, 257, 385, 513, 769, 1025, 1537,
        2049, 3073, 4097, 6145, 8193, 12289, 16385, 24577,
    ];
    const DIST_EXTRA: [u8; 30] = [
        0, 0, 0, 0, 1, 1, 2, 2, 3, 3, 4, 4, 5, 5, 6, 6, 7, 7, 8, 8, 9, 9, 10, 10, 11, 11, 12, 12,
        13, 13,
    ];
    let idx = DIST_BASE
        .iter()
        .rposition(|&base| dist >= base)
        .unwrap_or(0);
    bw.write_bits_msb(idx as u32, 5);
    let extra = DIST_EXTRA[idx];
    if extra > 0 {
        bw.write_bits_lsb((dist - DIST_BASE[idx]) as u32, extra);
    }
}

struct BitWriter<'a> {
    out: &'a mut Vec<u8>,
    buf: u32,
    bits: u8,
}

impl<'a> BitWriter<'a> {
    fn new(out: &'a mut Vec<u8>) -> Self {
        Self {
            out,
            buf: 0,
            bits: 0,
        }
    }

    fn write_bits_lsb(&mut self, value: u32, count: u8) {
        self.buf |= value << self.bits;
        self.bits += count;
        while self.bits >= 8 {
            self.out.push((self.buf & 0xff) as u8);
            self.buf >>= 8;
            self.bits -= 8;
        }
    }

    fn write_bits_msb(&mut self, value: u32, count: u8) {
        for shift in (0..count).rev() {
            let bit = (value >> shift) & 1;
            self.write_bits_lsb(bit, 1);
        }
    }

    fn finish(self) {
        if self.bits > 0 {
            self.out.push((self.buf & 0xff) as u8);
        }
    }
}

/// Encodes raw bytes using standard Base64 (RFC 4648, `=` padded).
pub fn base64_encode(input: &[u8]) -> String {
    const TABLE: &[u8; 64] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
    let mut out = String::with_capacity(input.len().div_ceil(3) * 4);
    let (chunks, rem) = input.as_chunks::<3>();
    for chunk in chunks {
        let n = (u32::from(chunk[0]) << 16) | (u32::from(chunk[1]) << 8) | u32::from(chunk[2]);
        out.push(TABLE[((n >> 18) & 0x3f) as usize] as char);
        out.push(TABLE[((n >> 12) & 0x3f) as usize] as char);
        out.push(TABLE[((n >> 6) & 0x3f) as usize] as char);
        out.push(TABLE[(n & 0x3f) as usize] as char);
    }
    match rem.len() {
        1 => {
            let n = u32::from(rem[0]) << 16;
            out.push(TABLE[((n >> 18) & 0x3f) as usize] as char);
            out.push(TABLE[((n >> 12) & 0x3f) as usize] as char);
            out.push('=');
            out.push('=');
        }
        2 => {
            let n = (u32::from(rem[0]) << 16) | (u32::from(rem[1]) << 8);
            out.push(TABLE[((n >> 18) & 0x3f) as usize] as char);
            out.push(TABLE[((n >> 12) & 0x3f) as usize] as char);
            out.push(TABLE[((n >> 6) & 0x3f) as usize] as char);
            out.push('=');
        }
        _ => {}
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn encodes_and_downscales_png_under_budget() {
        // Synthetic 1280x800 UI window with solid regions and some text-like stripes.
        let w = 1280u32;
        let h = 800u32;
        let mut rgba = vec![240u8; (w as usize) * (h as usize) * 4];
        for y in 0..h {
            for x in 0..w {
                let idx = ((y as usize) * (w as usize) + (x as usize)) * 4;
                if y < 48 {
                    rgba[idx] = 32;
                    rgba[idx + 1] = 40;
                    rgba[idx + 2] = 56;
                } else if (x % 37 == 0) && (y % 19 == 0) {
                    rgba[idx] = 10;
                    rgba[idx + 1] = 120;
                    rgba[idx + 2] = 220;
                }
                rgba[idx + 3] = 255;
            }
        }

        let encoded = encode_rgba_png_bounded(
            w,
            h,
            &rgba,
            DEFAULT_MAX_DIMENSION,
            DEFAULT_MAX_DIMENSION,
            DEFAULT_MAX_PNG_BYTES,
        )
        .expect("png encoding should succeed");

        assert!(encoded.bytes.starts_with(b"\x89PNG\r\n\x1a\n"));
        assert!(encoded.bytes.len() <= DEFAULT_MAX_PNG_BYTES);
        assert!(encoded.width <= DEFAULT_MAX_DIMENSION);
        assert_eq!(encoded.original_width, 1280);
        assert_eq!(encoded.original_height, 800);
        // Verify IEND chunk is present at the tail.
        assert_eq!(
            &encoded.bytes[encoded.bytes.len() - 8..encoded.bytes.len() - 4],
            b"IEND"
        );

        let b64 = base64_encode(&encoded.bytes);
        assert!(b64.len() < 30 * 1024);
    }
}
