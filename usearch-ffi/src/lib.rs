use std::ffi::{CStr, CString, c_char};
use std::panic::{AssertUnwindSafe, catch_unwind};
use std::ptr;
use std::slice;
use std::sync::Mutex;
use std::sync::OnceLock;

use usearch::{Index, IndexOptions, MetricKind, ScalarKind, VectorType, b1x8, ffi::Matches};

#[cfg(test)]
mod tests {
    use super::*;

    fn serialized_index(handle: *mut IndexHandle) -> Vec<u8> {
        let mut bytes = vec![0; bluge_usearch_index_serialized_length(handle)];
        let status =
            unsafe { bluge_usearch_index_save_buffer(handle, bytes.as_mut_ptr(), bytes.len()) };
        assert_eq!(status, 0);
        bytes
    }

    fn search(
        handle: *mut IndexHandle,
        query: &[f32],
        count: usize,
        filter: SearchFilter,
    ) -> (Vec<u64>, Vec<f32>) {
        let mut keys = vec![0; count];
        let mut distances = vec![0.0; count];
        let mut found = 0;
        let status = unsafe {
            match filter {
                SearchFilter::None => bluge_usearch_index_search(
                    handle,
                    query.as_ptr(),
                    query.len(),
                    count,
                    keys.as_mut_ptr(),
                    distances.as_mut_ptr(),
                    &mut found,
                ),
                SearchFilter::Allowed(filter_keys, len)
                | SearchFilter::Excluded(filter_keys, len) => {
                    let search = if matches!(filter, SearchFilter::Allowed(..)) {
                        bluge_usearch_index_search_filtered
                    } else {
                        bluge_usearch_index_search_excluded
                    };
                    search(
                        handle,
                        query.as_ptr(),
                        query.len(),
                        count,
                        filter_keys,
                        len,
                        keys.as_mut_ptr(),
                        distances.as_mut_ptr(),
                        &mut found,
                    )
                }
            }
        };
        assert_eq!(status, 0);
        keys.truncate(found);
        distances.truncate(found);
        (keys, distances)
    }

    fn get(handle: *mut IndexHandle, key: u64, dims: usize) -> Vec<f32> {
        let mut output = vec![0.0; dims];
        let mut found = 0;
        let status =
            unsafe { bluge_usearch_index_get(handle, key, output.as_mut_ptr(), dims, &mut found) };
        assert_eq!((status, found), (0, 1));
        output
    }

    #[test]
    fn native_quantization_reduces_serialized_size() {
        let dimensions = 512;
        assert!(bluge_usearch_index_create(dimensions, METRIC_COSINE, 0, 16, 128, 64).is_null());
        let mut f32_size = 0;
        for quantization in [
            QUANTIZATION_F32,
            QUANTIZATION_F16,
            QUANTIZATION_BF16,
            QUANTIZATION_I8,
            QUANTIZATION_E5M2,
            QUANTIZATION_B1,
        ] {
            let handle =
                bluge_usearch_index_create(dimensions, METRIC_COSINE, quantization, 16, 128, 64);
            assert!(!handle.is_null());
            let index = &handle_ref(handle).unwrap().index;
            index.reserve(16).unwrap();
            for position in 0..16 {
                let mut values = vec![0.0f32; dimensions];
                values[position] = 1.0;
                assert_eq!(
                    bluge_usearch_index_add(
                        handle,
                        position as u64 + 1,
                        values.as_ptr(),
                        dimensions
                    ),
                    0
                );
            }
            let mut query = vec![0.0f32; dimensions];
            query[3] = 1.0;
            assert_eq!(search(handle, &query, 1, SearchFilter::None).0, [4]);
            let bytes = serialized_index(handle);
            if quantization == QUANTIZATION_F32 {
                f32_size = bytes.len();
            } else {
                assert!(
                    bytes.len() * 4 < f32_size * 3,
                    "quantization {quantization}"
                );
            }
            unsafe { bluge_usearch_index_destroy(handle) };
        }
    }

    #[test]
    fn cosine_i8_linf_high_dim_recall_and_roundtrip() {
        let dims = 1024;
        let count = 256;
        let unit_vector = |cluster: usize, blocks: usize| {
            let mut values: Vec<f32> = (0..dims)
                .map(|position| {
                    let sign = if (cluster & (position / 2 % 8)).count_ones() % 2 == 0 {
                        1.0
                    } else {
                        -1.0
                    };
                    let base = if position % 32 < 16 { 0.9 } else { 1.1 };
                    let offset = if position < blocks * 32 {
                        if position % 2 == 0 { 0.065 } else { -0.065 }
                    } else {
                        0.0
                    };
                    sign * (base + offset)
                })
                .collect();
            let norm = values.iter().map(|value| value * value).sum::<f32>().sqrt();
            values.iter_mut().for_each(|value| *value /= norm);
            values
        };
        let vectors: Vec<f32> = (0..count)
            .flat_map(|row| unit_vector(row / 32, row % 32 + 1))
            .collect();
        let keys: Vec<u64> = (1..=count as u64).collect();
        let create = || {
            let handle =
                bluge_usearch_index_create(dims, METRIC_COSINE, QUANTIZATION_I8, 16, count, count);
            assert!(!handle.is_null());
            assert_eq!(bluge_usearch_index_reserve(handle, count), 0);
            handle
        };
        let writer = create();
        assert_eq!(
            unsafe {
                bluge_usearch_index_add_batch(writer, keys.as_ptr(), vectors.as_ptr(), count, dims)
            },
            0
        );
        let bytes = serialized_index(writer);
        let view = unsafe { bluge_usearch_index_view_buffer(bytes.as_ptr(), bytes.len()) };
        assert!(!view.is_null());
        let rebuilt = create();
        for &key in &keys {
            let values = get(view, key, dims);
            assert_eq!(
                bluge_usearch_index_add(rebuilt, key, values.as_ptr(), dims),
                0
            );
            assert_eq!(get(rebuilt, key, dims), values);
        }
        for cluster in 0..8 {
            for blocks in [0, 32] {
                let query = unit_vector(cluster, blocks);
                let mut exact: Vec<_> = keys
                    .iter()
                    .copied()
                    .zip(vectors.chunks_exact(dims))
                    .map(|(key, row)| {
                        (
                            key,
                            query
                                .iter()
                                .zip(row)
                                .map(|(left, right)| left * right)
                                .sum::<f32>(),
                        )
                    })
                    .collect();
                exact.sort_unstable_by(|left, right| right.1.total_cmp(&left.1));
                let before = search(writer, &query, 10, SearchFilter::None);
                let recall = before
                    .0
                    .iter()
                    .filter(|&&key| exact[..10].iter().any(|hit| hit.0 == key))
                    .count();
                assert!(
                    recall >= 9,
                    "cluster {cluster}, blocks {blocks}: recall {recall}/10"
                );
                assert_eq!(search(view, &query, 10, SearchFilter::None), before);
                assert_eq!(search(rebuilt, &query, 10, SearchFilter::None), before);
            }
        }
        for handle in [rebuilt, view, writer] {
            unsafe { bluge_usearch_index_destroy(handle) };
        }
    }

    #[test]
    fn b1_cosine_lifecycle_and_validation() {
        for (dims, metric) in [(256, METRIC_L2), (256, METRIC_DOT), (0, METRIC_COSINE)] {
            assert!(
                bluge_usearch_index_create(dims, metric, QUANTIZATION_B1, 16, 128, 64).is_null()
            );
        }
        for dims in [256, 13] {
            let create = || {
                let handle =
                    bluge_usearch_index_create(dims, METRIC_COSINE, QUANTIZATION_B1, 16, 128, 64);
                assert!(!handle.is_null());
                assert_eq!(bluge_usearch_index_reserve(handle, 4), 0);
                handle
            };
            let writer = create();
            let query: Vec<f32> = (0..dims)
                .map(|position| if position % 3 == 0 { 2.0 } else { -2.0 })
                .collect();
            let keys = [1, 2, 3, 4];
            let flipped = [0, 1, dims / 2, dims];
            let mut rows = Vec::new();
            for width in flipped {
                rows.extend(query.iter().enumerate().map(|(position, &value)| {
                    if position < width { -value } else { value }
                }));
            }
            assert_eq!(
                bluge_usearch_index_add(writer, keys[0], query.as_ptr(), dims),
                0
            );
            assert_eq!(
                unsafe {
                    bluge_usearch_index_add_batch(
                        writer,
                        keys[1..].as_ptr(),
                        rows[dims..].as_ptr(),
                        3,
                        dims,
                    )
                },
                0
            );
            assert_ne!(
                bluge_usearch_index_add(writer, 5, query.as_ptr(), dims - 1),
                0
            );
            let mut invalid = query.clone();
            invalid[0] = f32::NAN;
            assert_ne!(
                bluge_usearch_index_add(writer, 5, invalid.as_ptr(), dims),
                0
            );
            let index = &handle_ref(writer).unwrap().index;
            assert!(
                SearchFilter::None
                    .search(index, &query[..dims - 1], 4)
                    .is_err()
            );
            assert!(SearchFilter::None.search(index, &invalid, 4).is_err());
            let bytes = serialized_index(writer);
            let view = unsafe { bluge_usearch_index_view_buffer(bytes.as_ptr(), bytes.len()) };
            assert!(!view.is_null());
            let rebuilt = create();
            for (&key, row) in keys.iter().zip(rows.chunks_exact(dims)) {
                let expected: Vec<f32> = row
                    .iter()
                    .map(|&value| if value > 0.0 { 1.0 } else { 0.0 })
                    .collect();
                let unpacked = get(view, key, dims);
                assert_eq!(unpacked, expected);
                assert_eq!(
                    bluge_usearch_index_add(rebuilt, key, unpacked.as_ptr(), dims),
                    0
                );
                assert_eq!(get(rebuilt, key, dims), expected);
            }
            let before = search(writer, &query, 4, SearchFilter::None);
            assert_eq!(before.0, keys);
            assert!(before.1.windows(2).all(|pair| pair[0] < pair[1]));
            for (&distance, bits) in before.1.iter().zip(flipped) {
                let expected = 1.0 - (std::f32::consts::PI * bits as f32 / dims as f32).cos();
                assert!((0.0..=2.0).contains(&distance));
                assert!((distance - expected).abs() < 1e-6);
            }
            let selected = [2, 4];
            for handle in [writer, view, rebuilt] {
                assert_eq!(search(handle, &query, 4, SearchFilter::None), before);
                assert_eq!(
                    search(
                        handle,
                        &query,
                        4,
                        SearchFilter::Allowed(selected.as_ptr(), selected.len())
                    ),
                    (selected.to_vec(), vec![before.1[1], before.1[3]])
                );
                assert_eq!(
                    search(
                        handle,
                        &query,
                        4,
                        SearchFilter::Excluded(selected.as_ptr(), selected.len())
                    ),
                    (vec![1, 3], vec![before.1[0], before.1[2]])
                );
                unsafe { bluge_usearch_index_destroy(handle) };
            }
        }
    }

    #[test]
    fn e5m2_roundtrip() {
        let values = [0.5, -0.25, 2.0, 0.0];
        let writer =
            bluge_usearch_index_create(values.len(), METRIC_L2, QUANTIZATION_E5M2, 16, 128, 64);
        assert!(!writer.is_null());
        assert_eq!(bluge_usearch_index_reserve(writer, 1), 0);
        assert_eq!(
            bluge_usearch_index_add(writer, 7, values.as_ptr(), values.len()),
            0
        );
        let before = search(writer, &values, 1, SearchFilter::None);
        assert_eq!(before, (vec![7], vec![0.0]));
        let bytes = serialized_index(writer);
        let view = unsafe { bluge_usearch_index_view_buffer(bytes.as_ptr(), bytes.len()) };
        assert!(!view.is_null());
        assert_eq!(get(view, 7, values.len()), values);
        assert_eq!(search(view, &values, 1, SearchFilter::None), before);
        unsafe {
            bluge_usearch_index_destroy(view);
            bluge_usearch_index_destroy(writer);
        }
    }

    #[test]
    fn view_buffer_supports_search_and_get_but_not_mutation() {
        let writer = bluge_usearch_index_create(2, METRIC_L2, QUANTIZATION_F32, 16, 128, 64);
        assert_eq!(bluge_usearch_index_reserve(writer, 1), 0);
        let query = [1.0f32, 0.0];
        assert_eq!(
            bluge_usearch_index_add(writer, 7, query.as_ptr(), query.len()),
            0
        );
        let bytes = serialized_index(writer);
        unsafe { bluge_usearch_index_destroy(writer) };

        assert!(unsafe { bluge_usearch_index_view_buffer(ptr::null(), bytes.len()) }.is_null());
        assert!(unsafe { bluge_usearch_index_view_buffer(bytes.as_ptr(), 0) }.is_null());
        let view = unsafe { bluge_usearch_index_view_buffer(bytes.as_ptr(), bytes.len()) };
        assert!(!view.is_null());
        assert!(bluge_usearch_index_reserve_threads(view, 1, 2));
        assert_ne!(bluge_usearch_index_remove(view, 7), 0);
        assert_ne!(bluge_usearch_index_compact(view), 0);
        let mut keys = [0u64];
        let mut distances = [1.0f32];
        let mut count = 0;
        let status = unsafe {
            bluge_usearch_index_search(
                view,
                query.as_ptr(),
                query.len(),
                1,
                keys.as_mut_ptr(),
                distances.as_mut_ptr(),
                &mut count,
            )
        };
        assert_eq!((status, count, keys, distances), (0, 1, [7], [0.0]));
        let mut output = [0.0f32; 2];
        let status = unsafe {
            bluge_usearch_index_get(view, 7, output.as_mut_ptr(), output.len(), &mut count)
        };
        assert_eq!((status, count, output), (0, 1, query));
        unsafe { bluge_usearch_index_destroy(view) };
    }

    #[test]
    fn excluded_search_handles_empty_partial_and_full_lists() {
        let handle = bluge_usearch_index_create(2, METRIC_L2, QUANTIZATION_F32, 16, 128, 64);
        let index = &handle_ref(handle).unwrap().index;
        index.reserve(4).unwrap();
        for key in 1..=4 {
            index.add(key, &[key as f32, 0.0]).unwrap();
        }
        let query = [1.0f32, 0.0];
        for (excluded, expected) in [
            (&[][..], &[1, 2, 3, 4][..]),
            (&[1, 3][..], &[2, 4][..]),
            (&[1, 2, 3, 4][..], &[][..]),
        ] {
            let mut keys = [0u64; 4];
            let mut distances = [0.0f32; 4];
            let mut count = 4;
            let status = unsafe {
                bluge_usearch_index_search_excluded(
                    handle,
                    query.as_ptr(),
                    query.len(),
                    keys.len(),
                    excluded.as_ptr(),
                    excluded.len(),
                    keys.as_mut_ptr(),
                    distances.as_mut_ptr(),
                    &mut count,
                )
            };
            assert_eq!(status, 0);
            assert_eq!(&keys[..count], expected);
        }
        unsafe { bluge_usearch_index_destroy(handle) };
    }

    #[test]
    fn get_rejects_missing_key() {
        let handle = bluge_usearch_index_create(2, METRIC_L2, QUANTIZATION_F32, 16, 128, 64);
        let index = &handle_ref(handle).unwrap().index;
        index.reserve(1).unwrap();
        index.add(1, &[1.0f32, 0.0]).unwrap();
        let mut output = [0.0f32; 2];
        let mut count = 1;
        let status = unsafe {
            bluge_usearch_index_get(handle, 2, output.as_mut_ptr(), output.len(), &mut count)
        };
        assert_ne!(status, 0);
        assert_eq!(count, 0);
        unsafe { bluge_usearch_index_destroy(handle) };
    }

    #[test]
    fn filtered_search_uses_sorted_allowed_keys() {
        let handle = bluge_usearch_index_create(2, METRIC_L2, QUANTIZATION_F32, 16, 128, 64);
        let index = &handle_ref(handle).unwrap().index;
        index.reserve(4).unwrap();
        for key in 1..=4 {
            index.add(key, &[key as f32, 0.0]).unwrap();
        }
        let allowed = [2u64, 4];
        let query = [1.0f32, 0.0];
        let mut keys = [0u64; 4];
        let mut distances = [0.0f32; 4];
        let mut count = 0;
        let status = unsafe {
            bluge_usearch_index_search_filtered(
                handle,
                query.as_ptr(),
                2,
                4,
                allowed.as_ptr(),
                allowed.len(),
                keys.as_mut_ptr(),
                distances.as_mut_ptr(),
                &mut count,
            )
        };
        assert_eq!(status, 0);
        assert_eq!(&keys[..count], &allowed);
        unsafe { bluge_usearch_index_destroy(handle) };
    }

    #[test]
    fn compact_preserves_keys_and_subsequent_replacements() {
        let handle = bluge_usearch_index_create(32, METRIC_COSINE, QUANTIZATION_F32, 16, 128, 64);
        assert!(!handle.is_null());
        let index = &handle_ref(handle).unwrap().index;
        let value = |key: u64, revision: u64| -> Vec<f32> {
            (0..32)
                .map(|d| ((key * 1543 + d * 97 + revision * 13) % 997) as f32)
                .collect()
        };
        index.reserve(1000).unwrap();
        for key in 1..=1000 {
            index.add(key, &value(key, 0)).unwrap();
        }
        let mut revisions = vec![0; 1001];
        for round in 1..=4 {
            let keys: Vec<u64> = (0..10).map(|i| (i * 97 + round * 13) % 1000 + 1).collect();
            for key in &keys {
                index.remove(*key).unwrap();
            }
            assert_eq!(bluge_usearch_index_compact(handle), 0);
            assert_eq!(index.size(), 990);
            index.reserve(1000).unwrap();
            for key in keys {
                index.add(key, &value(key, round)).unwrap();
                revisions[key as usize] = round;
            }
            assert_eq!(index.size(), 1000);
            for key in 1..=1000 {
                let mut actual = vec![0f32; 32];
                assert_eq!(
                    index.get(key, &mut actual).unwrap(),
                    1,
                    "missing key {key} before reload"
                );
                assert_eq!(
                    actual,
                    value(key, revisions[key as usize]),
                    "wrong vector for key {key} before reload"
                );
            }
            let mut bytes = vec![0; index.serialized_length()];
            index.save_to_buffer(&mut bytes).unwrap();
            index.load_from_buffer(&bytes).unwrap();
            assert_eq!(index.size(), 1000);
            for key in 1..=1000 {
                let mut actual = vec![0f32; 32];
                assert_eq!(index.get(key, &mut actual).unwrap(), 1, "missing key {key}");
                assert_eq!(
                    actual,
                    value(key, revisions[key as usize]),
                    "wrong vector for key {key}"
                );
            }
        }
        unsafe { bluge_usearch_index_destroy(handle) };
    }
}

const METRIC_L2: u32 = 1;
const METRIC_DOT: u32 = 2;
const METRIC_COSINE: u32 = 3;
const QUANTIZATION_F32: u32 = 1;
const QUANTIZATION_F16: u32 = 2;
const QUANTIZATION_BF16: u32 = 3;
const QUANTIZATION_I8: u32 = 4;
const QUANTIZATION_E5M2: u32 = 5;
const QUANTIZATION_B1: u32 = 6;
const ABI_VERSION: u32 = 5;

static HARDWARE_COMPILED: OnceLock<CString> = OnceLock::new();
static HARDWARE_AVAILABLE: OnceLock<CString> = OnceLock::new();

pub struct IndexHandle {
    index: Index,
    read_only: bool,
    last_error: Mutex<Vec<u8>>,
}

impl IndexHandle {
    fn new(index: Index) -> Self {
        Self {
            index,
            read_only: false,
            last_error: Mutex::new(Vec::new()),
        }
    }

    fn clear_error(&self) {
        if let Ok(mut error) = self.last_error.lock() {
            error.clear();
        }
    }

    fn set_error(&self, error: impl ToString) -> i32 {
        if let Ok(mut message) = self.last_error.lock() {
            *message = error.to_string().into_bytes();
        }
        -1
    }
}

fn metric_kind(metric: u32) -> Result<MetricKind, String> {
    match metric {
        METRIC_L2 => Ok(MetricKind::L2sq),
        METRIC_DOT => Ok(MetricKind::IP),
        METRIC_COSINE => Ok(MetricKind::Cos),
        _ => Err(format!("unsupported metric {metric}")),
    }
}

fn quantization_kind(quantization: u32) -> Option<ScalarKind> {
    match quantization {
        QUANTIZATION_F32 => Some(ScalarKind::F32),
        QUANTIZATION_F16 => Some(ScalarKind::F16),
        QUANTIZATION_BF16 => Some(ScalarKind::BF16),
        QUANTIZATION_I8 => Some(ScalarKind::I8),
        QUANTIZATION_E5M2 => Some(ScalarKind::E5M2),
        QUANTIZATION_B1 => Some(ScalarKind::B1),
        _ => None,
    }
}

fn quantize_linf_i8(input: &[f32], out: &mut [i8]) -> Result<(), String> {
    if input.len() != out.len() {
        return Err("vector length must match index dimensionality".to_owned());
    }
    let mut max_abs = 0.0f32;
    for &value in input {
        if !value.is_finite() {
            return Err("vector contains non-finite value".to_owned());
        }
        max_abs = max_abs.max(value.abs());
    }
    if max_abs > 0.0 {
        let scale = 127.0 / f64::from(max_abs);
        for (&value, quantized) in input.iter().zip(out) {
            *quantized = (f64::from(value) * scale).round().clamp(-127.0, 127.0) as i8;
        }
    } else {
        out.fill(0);
    }
    Ok(())
}

fn pack_b1(input: &[f32], out: &mut [b1x8]) -> Result<(), String> {
    if out.len() != input.len().div_ceil(8) {
        return Err("invalid packed vector length".to_owned());
    }
    if input.iter().any(|value| !value.is_finite()) {
        return Err("vector contains non-finite value".to_owned());
    }
    out.fill(b1x8(0));
    for (position, &value) in input.iter().enumerate() {
        if value > 0.0 {
            out[position / 8].0 |= 128u8 >> (position & 7);
        }
    }
    Ok(())
}

fn normalize_b1_distances(distances: &mut [f32], dims: usize) {
    for distance in distances {
        *distance = 1.0 - (std::f32::consts::PI * (*distance / dims as f32).clamp(0.0, 1.0)).cos();
    }
}

fn add_vectors<'a>(
    index: &Index,
    rows: impl Iterator<Item = (u64, &'a [f32])>,
) -> Result<(), String> {
    let dims = index.dimensions();
    match index.scalar_kind() {
        ScalarKind::I8 if index.metric_kind() == MetricKind::Cos => {
            let mut buffer = vec![0i8; dims];
            for (key, vector) in rows {
                quantize_linf_i8(vector, &mut buffer)?;
                index.add(key, &buffer).map_err(|error| error.to_string())?;
            }
        }
        ScalarKind::B1 => {
            let mut buffer = vec![b1x8(0); dims.div_ceil(8)];
            for (key, vector) in rows {
                if vector.len() != dims {
                    return Err("vector length must match index dimensionality".to_owned());
                }
                pack_b1(vector, &mut buffer)?;
                index.add(key, &buffer).map_err(|error| error.to_string())?;
            }
        }
        _ => {
            for (key, vector) in rows {
                index.add(key, vector).map_err(|error| error.to_string())?;
            }
        }
    }
    Ok(())
}

fn c_path(path: *const c_char) -> Result<String, String> {
    if path.is_null() {
        return Err("path is null".to_owned());
    }
    // C callers own the path buffer for the duration of this call.
    let path = unsafe { CStr::from_ptr(path) };
    path.to_str()
        .map(str::to_owned)
        .map_err(|_| "path is not valid UTF-8".to_owned())
}

fn vector<'a>(data: *const f32, len: usize) -> Result<&'a [f32], String> {
    if data.is_null() {
        return Err("vector data is null".to_owned());
    }
    // The caller keeps the input slice alive until the FFI call returns.
    Ok(unsafe { slice::from_raw_parts(data, len) })
}

fn handle_ref<'a>(handle: *mut IndexHandle) -> Result<&'a IndexHandle, String> {
    if handle.is_null() {
        return Err("index handle is null".to_owned());
    }
    // The handle is created by this library and remains owned by the caller.
    Ok(unsafe { &*handle })
}

fn status(
    handle: *mut IndexHandle,
    operation: impl FnOnce(&IndexHandle) -> Result<(), String>,
) -> i32 {
    let handle = match handle_ref(handle) {
        Ok(handle) => handle,
        Err(_) => return -1,
    };
    handle.clear_error();
    match catch_unwind(AssertUnwindSafe(|| operation(handle))) {
        Ok(Ok(())) => 0,
        Ok(Err(error)) => handle.set_error(error),
        Err(_) => handle.set_error("native index operation panicked"),
    }
}

fn mutation_status(
    handle: *mut IndexHandle,
    operation: impl FnOnce(&IndexHandle) -> Result<(), String>,
) -> i32 {
    status(handle, |handle| {
        if handle.read_only {
            return Err("index view is read-only".to_owned());
        }
        operation(handle)
    })
}

#[unsafe(no_mangle)]
pub extern "C" fn bluge_usearch_abi_version() -> u32 {
    ABI_VERSION
}

/// Returns a pointer to a static, comma-separated list of ISAs compiled into
/// this binary. The pointer remains valid for the lifetime of the library.
#[unsafe(no_mangle)]
pub extern "C" fn bluge_usearch_hardware_acceleration_compiled() -> *const c_char {
    HARDWARE_COMPILED
        .get_or_init(|| {
            CString::new(usearch::hardware_acceleration_compiled())
                .expect("USearch hardware acceleration list contains NUL")
        })
        .as_ptr()
}

/// Returns a pointer to a static, comma-separated list of ISAs available on
/// the current CPU. The pointer remains valid for the lifetime of the library.
#[unsafe(no_mangle)]
pub extern "C" fn bluge_usearch_hardware_acceleration_available() -> *const c_char {
    HARDWARE_AVAILABLE
        .get_or_init(|| {
            CString::new(usearch::hardware_acceleration_available())
                .expect("USearch hardware availability list contains NUL")
        })
        .as_ptr()
}

#[unsafe(no_mangle)]
pub extern "C" fn bluge_usearch_index_create(
    dimensions: usize,
    metric: u32,
    quantization: u32,
    connectivity: usize,
    expansion_add: usize,
    expansion_search: usize,
) -> *mut IndexHandle {
    let Some(quantization) = quantization_kind(quantization) else {
        return ptr::null_mut();
    };
    if quantization == ScalarKind::B1 && (metric != METRIC_COSINE || dimensions == 0) {
        return ptr::null_mut();
    }
    let result = catch_unwind(AssertUnwindSafe(|| {
        let options = IndexOptions {
            dimensions,
            metric: if quantization == ScalarKind::B1 {
                MetricKind::Hamming
            } else {
                metric_kind(metric)?
            },
            quantization,
            connectivity,
            expansion_add,
            expansion_search,
            multi: false,
        };
        Index::new(&options)
            .map(IndexHandle::new)
            .map_err(|error| error.to_string())
    }));

    match result {
        Ok(Ok(handle)) => Box::into_raw(Box::new(handle)),
        _ => ptr::null_mut(),
    }
}

#[unsafe(no_mangle)]
pub extern "C" fn bluge_usearch_index_open(path: *const c_char) -> *mut IndexHandle {
    let result = catch_unwind(AssertUnwindSafe(|| {
        let path = c_path(path)?;
        Index::restore(&path)
            .map(IndexHandle::new)
            .map_err(|error| error.to_string())
    }));

    match result {
        Ok(Ok(handle)) => Box::into_raw(Box::new(handle)),
        _ => ptr::null_mut(),
    }
}

/// # Safety
///
/// `handle` must be a pointer returned by this library and must not be used
/// again after destruction.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn bluge_usearch_index_destroy(handle: *mut IndexHandle) {
    if !handle.is_null() {
        // Reclaims the allocation created by index_create/index_open.
        unsafe { drop(Box::from_raw(handle)) };
    }
}

#[unsafe(no_mangle)]
pub extern "C" fn bluge_usearch_index_dimensions(handle: *mut IndexHandle) -> usize {
    match handle_ref(handle) {
        Ok(handle) => handle.index.dimensions(),
        Err(_) => 0,
    }
}

#[unsafe(no_mangle)]
pub extern "C" fn bluge_usearch_index_size(handle: *mut IndexHandle) -> usize {
    match handle_ref(handle) {
        Ok(handle) => handle.index.size(),
        Err(_) => 0,
    }
}

#[unsafe(no_mangle)]
pub extern "C" fn bluge_usearch_index_serialized_length(handle: *mut IndexHandle) -> usize {
    match handle_ref(handle) {
        Ok(handle) => handle.index.serialized_length(),
        Err(_) => 0,
    }
}

/// # Safety
///
/// `handle` must be live. When `output` is non-null, it must point to a
/// writable buffer of at least `capacity` bytes.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn bluge_usearch_index_save_buffer(
    handle: *mut IndexHandle,
    output: *mut u8,
    capacity: usize,
) -> i32 {
    status(handle, |handle| {
        let required = handle.index.serialized_length();
        if capacity < required {
            return Err(format!(
                "serialization buffer has {capacity} bytes, needs {required}"
            ));
        }
        if required != 0 && output.is_null() {
            return Err("serialization output buffer is null".to_owned());
        }
        let output = unsafe { slice::from_raw_parts_mut(output, capacity) };
        handle
            .index
            .save_to_buffer(output)
            .map_err(|error| error.to_string())
    })
}

/// # Safety
/// `data` must contain `length` readable bytes and remain valid and unchanged
/// until the returned handle has been destroyed.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn bluge_usearch_index_view_buffer(
    data: *const u8,
    length: usize,
) -> *mut IndexHandle {
    if data.is_null() || length == 0 {
        return ptr::null_mut();
    }
    let data = unsafe { slice::from_raw_parts(data, length) };
    let result = catch_unwind(AssertUnwindSafe(|| {
        Index::metadata_from_buffer(data).and_then(|metadata| {
            let index = Index::new(&metadata.into())?;
            unsafe { index.view_from_buffer(data)? };
            let mut handle = IndexHandle::new(index);
            handle.read_only = true;
            Ok(handle)
        })
    }));
    match result {
        Ok(Ok(handle)) => Box::into_raw(Box::new(handle)),
        _ => ptr::null_mut(),
    }
}

#[unsafe(no_mangle)]
pub extern "C" fn bluge_usearch_index_reserve(handle: *mut IndexHandle, capacity: usize) -> i32 {
    mutation_status(handle, |handle| {
        handle
            .index
            .reserve(capacity)
            .map_err(|error| error.to_string())
    })
}

// USearch cannot shrink member capacity without corrupting its lookup table.
// Callers serialize this operation against all handle access.
#[unsafe(no_mangle)]
pub extern "C" fn bluge_usearch_index_reserve_threads(
    handle: *mut IndexHandle,
    capacity: usize,
    threads: usize,
) -> bool {
    status(handle, |handle| {
        let capacity = capacity.max(handle.index.capacity());
        handle
            .index
            .reserve_capacity_and_threads(capacity, threads)
            .map_err(|error| error.to_string())
    }) == 0
}

#[unsafe(no_mangle)]
pub extern "C" fn bluge_usearch_index_add(
    handle: *mut IndexHandle,
    key: u64,
    data: *const f32,
    len: usize,
) -> i32 {
    mutation_status(handle, |handle| {
        let data = vector(data, len)?;
        add_vectors(&handle.index, std::iter::once((key, data)))
    })
}

/// Adds row-major vectors in one FFI call.
///
/// # Safety
///
/// `keys` must contain `count` entries and `vectors` must contain
/// `count * dimensions` entries for the duration of this call.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn bluge_usearch_index_add_batch(
    handle: *mut IndexHandle,
    keys: *const u64,
    vectors: *const f32,
    count: usize,
    dimensions: usize,
) -> i32 {
    mutation_status(handle, |handle| {
        if count == 0 {
            return Ok(());
        }
        if keys.is_null() || vectors.is_null() {
            return Err("batch input buffer is null".to_owned());
        }
        let value_count = count
            .checked_mul(dimensions)
            .ok_or_else(|| "batch vector length overflow".to_owned())?;
        let keys = unsafe { slice::from_raw_parts(keys, count) };
        let vectors = unsafe { slice::from_raw_parts(vectors, value_count) };
        add_vectors(
            &handle.index,
            keys.iter().copied().zip(vectors.chunks_exact(dimensions)),
        )
    })
}

/// # Safety
///
/// `handle`, `output`, and `out_count` must remain valid for the duration of
/// this call. `output` must have room for at least `capacity` float values.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn bluge_usearch_index_get(
    handle: *mut IndexHandle,
    key: u64,
    output: *mut f32,
    capacity: usize,
    out_count: *mut usize,
) -> i32 {
    let handle = match handle_ref(handle) {
        Ok(handle) => handle,
        Err(_) => return -1,
    };
    if out_count.is_null() {
        return handle.set_error("output count is null");
    }
    unsafe { *out_count = 0 };
    handle.clear_error();
    let result = catch_unwind(AssertUnwindSafe(|| {
        if capacity != 0 && output.is_null() {
            return Err("vector output buffer is null".to_owned());
        }
        let output = unsafe { slice::from_raw_parts_mut(output, capacity) };
        let count = handle
            .index
            .get(key, output)
            .map_err(|error| error.to_string())?;
        unsafe { *out_count = count };
        if count != 1 {
            return Err("invalid vector count".to_owned());
        }
        Ok(())
    }));
    match result {
        Ok(Ok(())) => 0,
        Ok(Err(error)) => handle.set_error(error),
        Err(_) => handle.set_error("native index operation panicked"),
    }
}

#[unsafe(no_mangle)]
pub extern "C" fn bluge_usearch_index_remove(handle: *mut IndexHandle, key: u64) -> i32 {
    mutation_status(handle, |handle| {
        handle
            .index
            .remove(key)
            .map(|_| ())
            .map_err(|error| error.to_string())
    })
}

/// Removes multiple keys in one FFI call.
///
/// # Safety
///
/// `keys` must contain `count` entries for the duration of this call.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn bluge_usearch_index_remove_batch(
    handle: *mut IndexHandle,
    keys: *const u64,
    count: usize,
) -> i32 {
    mutation_status(handle, |handle| {
        if count == 0 {
            return Ok(());
        }
        if keys.is_null() {
            return Err("batch key buffer is null".to_owned());
        }
        let keys = unsafe { slice::from_raw_parts(keys, count) };
        for key in keys {
            handle
                .index
                .remove(*key)
                .map_err(|error| error.to_string())?;
        }
        Ok(())
    })
}

#[unsafe(no_mangle)]
pub extern "C" fn bluge_usearch_index_compact(handle: *mut IndexHandle) -> i32 {
    mutation_status(handle, |handle| {
        handle.index.compact().map_err(|error| error.to_string())
    })
}

#[unsafe(no_mangle)]
pub extern "C" fn bluge_usearch_index_save(handle: *mut IndexHandle, path: *const c_char) -> i32 {
    status(handle, |handle| {
        let path = c_path(path)?;
        handle.index.save(&path).map_err(|error| error.to_string())
    })
}

enum SearchFilter {
    None,
    Allowed(*const u64, usize),
    Excluded(*const u64, usize),
}

impl SearchFilter {
    fn search(self, index: &Index, query: &[f32], count: usize) -> Result<Option<Matches>, String> {
        match index.scalar_kind() {
            ScalarKind::I8 if index.metric_kind() == MetricKind::Cos => {
                let mut buffer = vec![0i8; index.dimensions()];
                quantize_linf_i8(query, &mut buffer)?;
                self.search_typed(index, &buffer, count)
            }
            ScalarKind::B1 => {
                let dims = index.dimensions();
                if query.len() != dims {
                    return Err("vector length must match index dimensionality".to_owned());
                }
                let mut buffer = vec![b1x8(0); dims.div_ceil(8)];
                pack_b1(query, &mut buffer)?;
                let mut matches = self.search_typed(index, &buffer, count)?;
                if let Some(matches) = &mut matches {
                    normalize_b1_distances(&mut matches.distances, dims);
                }
                Ok(matches)
            }
            _ => self.search_typed(index, query, count),
        }
    }

    fn search_typed<T: VectorType>(
        self,
        index: &Index,
        query: &[T],
        count: usize,
    ) -> Result<Option<Matches>, String> {
        let matches = match self {
            Self::Allowed(_, 0) => return Ok(None),
            Self::None | Self::Excluded(_, 0) => index.search(query, count),
            Self::Allowed(keys, len) | Self::Excluded(keys, len) => {
                if keys.is_null() {
                    return Err("search key buffer is null".to_owned());
                }
                let keys = unsafe { slice::from_raw_parts(keys, len) };
                let exclude = matches!(self, Self::Excluded(..));
                index.filtered_search(query, count, |key| {
                    keys.binary_search(&key).is_ok() != exclude
                })
            }
        };
        matches.map(Some).map_err(|error| error.to_string())
    }
}

struct SearchOutput {
    keys: *mut u64,
    distances: *mut f32,
    count: *mut usize,
}

fn search_index(
    handle: *mut IndexHandle,
    query: *const f32,
    query_len: usize,
    count: usize,
    filter: SearchFilter,
    output: SearchOutput,
) -> i32 {
    status(handle, |handle| {
        if output.count.is_null() {
            return Err("output count is null".to_owned());
        }
        unsafe { *output.count = 0 };
        let query = vector(query, query_len)?;
        let Some(matches) = filter.search(&handle.index, query, count)? else {
            return Ok(());
        };
        if matches.keys.is_empty() {
            return Ok(());
        }
        if output.keys.is_null() || output.distances.is_null() {
            return Err("search output buffer is null".to_owned());
        }
        unsafe {
            ptr::copy_nonoverlapping(matches.keys.as_ptr(), output.keys, matches.keys.len());
            ptr::copy_nonoverlapping(
                matches.distances.as_ptr(),
                output.distances,
                matches.distances.len(),
            );
            *output.count = matches.keys.len();
        }
        Ok(())
    })
}

/// # Safety
///
/// `handle`, `query`, and the output buffers must remain valid for the
/// duration of this call. Output buffers must have room for `count` entries.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn bluge_usearch_index_search(
    handle: *mut IndexHandle,
    query: *const f32,
    query_len: usize,
    count: usize,
    out_keys: *mut u64,
    out_distances: *mut f32,
    out_count: *mut usize,
) -> i32 {
    search_index(
        handle,
        query,
        query_len,
        count,
        SearchFilter::None,
        SearchOutput {
            keys: out_keys,
            distances: out_distances,
            count: out_count,
        },
    )
}

/// # Safety
/// All buffers remain valid until return; output buffers hold `count` entries.
/// `allowed_keys` contains `allowed_count` ascending, unique keys.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn bluge_usearch_index_search_filtered(
    handle: *mut IndexHandle,
    query: *const f32,
    query_len: usize,
    count: usize,
    allowed_keys: *const u64,
    allowed_count: usize,
    out_keys: *mut u64,
    out_distances: *mut f32,
    out_count: *mut usize,
) -> i32 {
    search_index(
        handle,
        query,
        query_len,
        count,
        SearchFilter::Allowed(allowed_keys, allowed_count),
        SearchOutput {
            keys: out_keys,
            distances: out_distances,
            count: out_count,
        },
    )
}

/// # Safety
/// All buffers remain valid until return; output buffers hold `count` entries.
/// `excluded_keys` contains `excluded_count` ascending, unique keys.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn bluge_usearch_index_search_excluded(
    handle: *mut IndexHandle,
    query: *const f32,
    query_len: usize,
    count: usize,
    excluded_keys: *const u64,
    excluded_count: usize,
    out_keys: *mut u64,
    out_distances: *mut f32,
    out_count: *mut usize,
) -> i32 {
    search_index(
        handle,
        query,
        query_len,
        count,
        SearchFilter::Excluded(excluded_keys, excluded_count),
        SearchOutput {
            keys: out_keys,
            distances: out_distances,
            count: out_count,
        },
    )
}

/// # Safety
///
/// `handle` must be a live pointer returned by this library. When `output` is
/// non-null, it must point to a writable buffer of at least `capacity` bytes.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn bluge_usearch_index_last_error(
    handle: *mut IndexHandle,
    output: *mut u8,
    capacity: usize,
) -> usize {
    let handle = match handle_ref(handle) {
        Ok(handle) => handle,
        Err(_) => return 0,
    };
    let error = match handle.last_error.lock() {
        Ok(error) => error,
        Err(_) => return 0,
    };
    if !output.is_null() && capacity != 0 {
        let count = error.len().min(capacity);
        unsafe { ptr::copy_nonoverlapping(error.as_ptr(), output, count) };
    }
    error.len()
}
