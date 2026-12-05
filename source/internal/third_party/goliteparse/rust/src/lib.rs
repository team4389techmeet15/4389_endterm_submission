//! LiteParse behind a plain C ABI for wasm32-wasip1, loaded by the goliteparse Go package
//! with wazero.
//!
//! Buffers: the host gets a buffer with `glp_alloc(len)`, writes into it and passes it to
//! a call, which takes ownership and frees it. A call returns `(ptr << 32) | len` of a
//! result buffer that the host reads and then frees with `glp_free(ptr, len)`.
//!
//! Each PDF page yields two readings that are never merged: the embedded text layer
//! (parsed with OCR off) and OCR of the rendered page alone.

mod wasi_stubs;

use std::sync::{Arc, OnceLock};

use base64::Engine as _;
use liteparse::config::LiteParseConfig;
use liteparse::ocr::ocria::{OcriaEngine, OcriaModels, RecModel};
use liteparse::ocr::{EncodedOcrImage, OcrEngine, OcrImage, OcrImageFormat, OcrOptions};
use liteparse::parser::LiteParse;
use liteparse::stages::{self, ScreenshotOptions};
use liteparse::types::PdfInput;
use serde::{Deserialize, Serialize};

static ENGINE: OnceLock<Arc<OcriaEngine>> = OnceLock::new();

const ENGINE_NAME: &str = concat!("liteparse 2.21.2, ocria-nano 1.0.0 latin, goliteparse-wasm ", env!("CARGO_PKG_VERSION"));

// ---------------------------------------------------------------------------
// Buffers
// ---------------------------------------------------------------------------

#[unsafe(no_mangle)]
pub extern "C" fn glp_alloc(len: u32) -> *mut u8 {
    if len == 0 {
        return std::ptr::null_mut();
    }
    Box::into_raw(vec![0u8; len as usize].into_boxed_slice()) as *mut u8
}

/// # Safety
/// `ptr` and `len` must come from `glp_alloc` or from a call's result.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn glp_free(ptr: *mut u8, len: u32) {
    if !ptr.is_null() && len > 0 {
        drop(unsafe { Box::from_raw(std::ptr::slice_from_raw_parts_mut(ptr, len as usize)) });
    }
}

unsafe fn take(ptr: *mut u8, len: u32) -> Vec<u8> {
    if ptr.is_null() || len == 0 {
        return Vec::new();
    }
    unsafe { Box::from_raw(std::ptr::slice_from_raw_parts_mut(ptr, len as usize)) }.into_vec()
}

fn give(out: Vec<u8>) -> u64 {
    let len = out.len() as u64;
    let ptr = Box::into_raw(out.into_boxed_slice()) as *mut u8 as u64;
    (ptr << 32) | len
}

// ---------------------------------------------------------------------------
// Models
// ---------------------------------------------------------------------------

/// Loads the ocria-nano bundle: repeated `u32 LE name length, name, u32 LE data length,
/// data`. Returns "ok" or an error text.
///
/// # Safety
/// See `glp_free`.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn glp_load_models(ptr: *mut u8, len: u32, b_ptr: *mut u8, b_len: u32) -> u64 {
    let bundle = unsafe { take(ptr, len) };
    drop(unsafe { take(b_ptr, b_len) });
    give(match load_models(&bundle) {
        Ok(()) => b"ok".to_vec(),
        Err(e) => e.into_bytes(),
    })
}

fn load_models(bundle: &[u8]) -> Result<(), String> {
    if ENGINE.get().is_some() {
        return Ok(());
    }
    let mut files = std::collections::HashMap::new();
    let mut rest = bundle;
    let next = |rest: &mut &[u8]| -> Result<Vec<u8>, String> {
        if rest.len() < 4 {
            return Err("truncated bundle".into());
        }
        let n = u32::from_le_bytes(rest[..4].try_into().unwrap()) as usize;
        if rest.len() < 4 + n {
            return Err("truncated bundle".into());
        }
        let v = rest[4..4 + n].to_vec();
        *rest = &rest[4 + n..];
        Ok(v)
    };
    while !rest.is_empty() {
        let name = String::from_utf8(next(&mut rest)?).map_err(|_| "bad file name")?;
        let data = next(&mut rest)?;
        liteparse::ocr::ocria::package::check(&name, &data)?;
        files.insert(name, data);
    }
    let mut get = |n: &str| files.remove(n).ok_or_else(|| format!("{n} missing from bundle"));
    let models = OcriaModels {
        det: get("det.onnx")?,
        det_meta: get("det.meta.json").ok(),
        router: get("router.onnx")?,
        latin: RecModel { onnx: get("rec_latin.onnx")?, charset: get("rec_latin.charset.json")?, meta: None },
        cjk: None,
        rtl: None,
        world: None,
    };
    let engine = OcriaEngine::from_models(&models, Default::default()).map_err(|e| e.to_string())?;
    let _ = ENGINE.set(Arc::new(engine));
    Ok(())
}

// ---------------------------------------------------------------------------
// Read
// ---------------------------------------------------------------------------

#[derive(Deserialize)]
struct ReadOptions {
    ocr: bool,
    renders: bool,
    dpi: u32,
    max_pages: usize,
    /// 1-based pages to read; empty means every page up to max_pages.
    #[serde(default)]
    pages: Vec<u32>,
}

#[derive(Serialize)]
struct Line {
    text: String,
    x: f32,
    y: f32,
    width: f32,
    height: f32,
    confidence: f32,
}

#[derive(Serialize)]
struct Page {
    number: u32,
    width: f32,
    height: f32,
    text_layer: Vec<Line>,
    ocr: Vec<Line>,
    #[serde(skip_serializing_if = "Option::is_none")]
    render: Option<String>,
}

#[derive(Serialize)]
struct Document {
    kind: &'static str,
    pages: Vec<Page>,
    engine: &'static str,
}

#[derive(Serialize)]
struct Reply {
    #[serde(skip_serializing_if = "Option::is_none")]
    document: Option<Document>,
    #[serde(skip_serializing_if = "Option::is_none")]
    error: Option<String>,
}

/// Reads one PDF or image. `b` holds the ReadOptions JSON.
///
/// # Safety
/// See `glp_free`.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn glp_read(ptr: *mut u8, len: u32, b_ptr: *mut u8, b_len: u32) -> u64 {
    let doc = unsafe { take(ptr, len) };
    let opts = unsafe { take(b_ptr, b_len) };
    let reply = match serde_json::from_slice::<ReadOptions>(&opts) {
        Ok(opts) => match read(doc, &opts) {
            Ok(d) => Reply { document: Some(d), error: None },
            Err(e) => Reply { document: None, error: Some(e) },
        },
        Err(e) => Reply { document: None, error: Some(format!("options: {e}")) },
    };
    give(serde_json::to_vec(&reply).unwrap_or_else(|_| br#"{"error":"encode"}"#.to_vec()))
}

fn read(input: Vec<u8>, opts: &ReadOptions) -> Result<Document, String> {
    let head = &input[..input.len().min(1024)];
    if !head.windows(5).any(|w| w == b"%PDF-") {
        return read_image(&input, opts);
    }
    let kind = "pdf";
    let pdf = input;
    let dpi = opts.dpi.clamp(72, 400) as f32;
    let max_pages = opts.max_pages.clamp(1, 200);

    // Reading 1: the text layer, with OCR off. An image wrapped as a PDF has none.
    let mut cfg = LiteParseConfig::default();
    cfg.ocr_enabled = false;
    cfg.max_pages = max_pages;
    if !opts.pages.is_empty() {
        cfg.target_pages = Some(opts.pages.iter().map(|n| n.to_string()).collect::<Vec<_>>().join(","));
    }
    cfg.quiet = true;
    let parsed = futures_executor::block_on(LiteParse::new(cfg).parse_input(PdfInput::Bytes(pdf.clone())))
        .map_err(|e| format!("parse: {e}"))?;
    let mut pages: Vec<Page> = parsed
        .pages
        .iter()
        .map(|p| Page {
            number: p.page_number as u32,
            width: p.page_width,
            height: p.page_height,
            text_layer: {
                p.projected_lines
                    .iter()
                    .filter(|l| !l.text.trim().is_empty())
                    .map(|l| Line {
                        text: l.text.clone(),
                        x: l.bbox.x,
                        y: l.bbox.y,
                        width: l.bbox.width,
                        height: l.bbox.height,
                        confidence: 1.0,
                    })
                    .collect()
            },
            ocr: Vec::new(),
            render: None,
        })
        .collect();

    if !opts.ocr && !opts.renders {
        return Ok(Document { kind, pages, engine: ENGINE_NAME });
    }
    let engine = match (opts.ocr, ENGINE.get()) {
        (true, None) => return Err("OCR requested before models were loaded".into()),
        (_, e) => e.cloned(),
    };

    // Reading 2: OCR of each rendered page on its own.
    let lib = pdfium::Library::init();
    // pdfium reads the bytes in place: the input must outlive the document.
    let input = PdfInput::Bytes(pdf);
    let document = stages::open(&lib, &input, None, &[]).map_err(|e| format!("open: {e}"))?;
    let numbers: Vec<u32> = pages.iter().map(|p| p.number).collect();
    let shots = stages::screenshots(
        &document,
        Some(&numbers),
        &ScreenshotOptions { dpi, detect_rects: false, render_form_fields: true, continue_on_page_error: false },
    )
    .map_err(|e| format!("render: {e}"))?;
    let to_pt = 72.0 / dpi;
    for shot in shots {
        let Some(page) = pages.iter_mut().find(|p| p.number == shot.page_num) else { continue };
        if let Some(engine) = &engine {
            let image = OcrImage::Encoded {
                image: EncodedOcrImage { data: shot.image_bytes.clone(), format: OcrImageFormat::Png },
                width: shot.width,
                height: shot.height,
            };
            let options = OcrOptions { language: "eng".into(), dpi, request_fields: Default::default() };
            let found = futures_executor::block_on(engine.recognize_image(&image, &options))
                .map_err(|e| format!("ocr page {}: {e}", shot.page_num))?;
            page.ocr = found
                .into_iter()
                .filter(|r| !r.text.trim().is_empty())
                .map(|r| Line {
                    text: r.text,
                    x: r.bbox[0] * to_pt,
                    y: r.bbox[1] * to_pt,
                    width: (r.bbox[2] - r.bbox[0]) * to_pt,
                    height: (r.bbox[3] - r.bbox[1]) * to_pt,
                    confidence: r.confidence,
                })
                .collect();
        }
        if opts.renders {
            page.render = Some(base64::engine::general_purpose::STANDARD.encode(&shot.image_bytes));
        }
    }
    Ok(Document { kind, pages, engine: ENGINE_NAME })
}

/// Longest side an image is scaled down to before OCR.
const MAX_IMAGE_SIDE: u32 = 4000;

/// A photo or scan: one page, OCR only. Its size in points assumes 150 dpi.
fn read_image(input: &[u8], opts: &ReadOptions) -> Result<Document, String> {
    let mut img = image::load_from_memory(input).map_err(|e| format!("image: {e}"))?;
    if img.width().max(img.height()) > MAX_IMAGE_SIDE {
        img = img.resize(MAX_IMAGE_SIDE, MAX_IMAGE_SIDE, image::imageops::FilterType::Triangle);
    }
    let rgb = img.to_rgb8();
    let (w, h) = rgb.dimensions();
    let assumed_dpi = 150.0f32;
    let to_pt = 72.0 / assumed_dpi;
    let mut page = Page {
        number: 1,
        width: w as f32 * to_pt,
        height: h as f32 * to_pt,
        text_layer: Vec::new(),
        ocr: Vec::new(),
        render: None,
    };
    if opts.renders {
        let mut png = Vec::new();
        image::DynamicImage::ImageRgb8(rgb.clone())
            .write_to(&mut std::io::Cursor::new(&mut png), image::ImageFormat::Png)
            .map_err(|e| format!("render: {e}"))?;
        page.render = Some(base64::engine::general_purpose::STANDARD.encode(&png));
    }
    if opts.ocr {
        let engine = ENGINE.get().ok_or("OCR requested before models were loaded")?;
        let image = OcrImage::Pixels { data: rgb.into_raw(), width: w, height: h, grayscale: false };
        let options = OcrOptions { language: "eng".into(), dpi: assumed_dpi, request_fields: Default::default() };
        let found = futures_executor::block_on(engine.recognize_image(&image, &options)).map_err(|e| format!("ocr: {e}"))?;
        page.ocr = found
            .into_iter()
            .filter(|r| !r.text.trim().is_empty())
            .map(|r| Line {
                text: r.text,
                x: r.bbox[0] * to_pt,
                y: r.bbox[1] * to_pt,
                width: (r.bbox[2] - r.bbox[0]) * to_pt,
                height: (r.bbox[3] - r.bbox[1]) * to_pt,
                confidence: r.confidence,
            })
            .collect();
    }
    Ok(Document { kind: "image", pages: vec![page], engine: ENGINE_NAME })
}
