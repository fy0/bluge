#ifndef BLUGE_USEARCH_H
#define BLUGE_USEARCH_H

#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

/* Bluge requires ABI 5. */
uint32_t bluge_usearch_abi_version(void);

/* Returned strings are owned by the DLL and remain valid until unload. */
const char *bluge_usearch_hardware_acceleration_compiled(void);
const char *bluge_usearch_hardware_acceleration_available(void);

/* Metric values shared with the Go adapter. */
enum {
    BLUGE_USEARCH_METRIC_L2 = 1,
    BLUGE_USEARCH_METRIC_DOT = 2,
    BLUGE_USEARCH_METRIC_COSINE = 3
};

enum {
    BLUGE_USEARCH_QUANTIZATION_F32 = 1,
    BLUGE_USEARCH_QUANTIZATION_F16 = 2,
    BLUGE_USEARCH_QUANTIZATION_BF16 = 3,
    BLUGE_USEARCH_QUANTIZATION_I8 = 4
};

typedef struct bluge_usearch_index bluge_usearch_index;

bluge_usearch_index *bluge_usearch_index_create(
    size_t dimensions,
    uint32_t metric,
    uint32_t quantization,
    size_t connectivity,
    size_t expansion_add,
    size_t expansion_search);
bluge_usearch_index *bluge_usearch_index_open(const char *path);
void bluge_usearch_index_destroy(bluge_usearch_index *handle);
size_t bluge_usearch_index_dimensions(bluge_usearch_index *handle);
size_t bluge_usearch_index_size(bluge_usearch_index *handle);
size_t bluge_usearch_index_serialized_length(bluge_usearch_index *handle);
int32_t bluge_usearch_index_save_buffer(
    bluge_usearch_index *handle,
    uint8_t *output,
    size_t capacity);
/* The read-only view borrows data, which must stay valid and unchanged until destroy returns. */
bluge_usearch_index *bluge_usearch_index_view_buffer(
    const uint8_t *data,
    size_t length);
int32_t bluge_usearch_index_reserve(bluge_usearch_index *handle, size_t capacity);
/* This call must not overlap other handle operations.
 * USearch member capacity cannot shrink. */
bool bluge_usearch_index_reserve_threads(
    bluge_usearch_index *handle,
    size_t capacity,
    size_t threads);
int32_t bluge_usearch_index_add(
    bluge_usearch_index *handle,
    uint64_t key,
    const float *data,
    size_t len);
int32_t bluge_usearch_index_add_batch(
    bluge_usearch_index *handle,
    const uint64_t *keys,
    const float *vectors,
    size_t count,
    size_t dimensions);
int32_t bluge_usearch_index_get(
    bluge_usearch_index *handle,
    uint64_t key,
    float *output,
    size_t capacity,
    size_t *out_count);
int32_t bluge_usearch_index_remove(bluge_usearch_index *handle, uint64_t key);
int32_t bluge_usearch_index_remove_batch(
    bluge_usearch_index *handle,
    const uint64_t *keys,
    size_t count);
int32_t bluge_usearch_index_compact(bluge_usearch_index *handle);
int32_t bluge_usearch_index_save(bluge_usearch_index *handle, const char *path);
int32_t bluge_usearch_index_search(
    bluge_usearch_index *handle,
    const float *query,
    size_t query_len,
    size_t count,
    uint64_t *out_keys,
    float *out_distances,
    size_t *out_count);
/* allowed_keys contains allowed_count ascending, unique keys. */
int32_t bluge_usearch_index_search_filtered(
    bluge_usearch_index *handle,
    const float *query,
    size_t query_len,
    size_t count,
    const uint64_t *allowed_keys,
    size_t allowed_count,
    uint64_t *out_keys,
    float *out_distances,
    size_t *out_count);

/* excluded_keys contains excluded_count ascending, unique keys. Zero means unfiltered search. */
int32_t bluge_usearch_index_search_excluded(
    bluge_usearch_index *handle,
    const float *query,
    size_t query_len,
    size_t count,
    const uint64_t *excluded_keys,
    size_t excluded_count,
    uint64_t *out_keys,
    float *out_distances,
    size_t *out_count);

/* Returns the required byte count. Copies at most capacity bytes. */
size_t bluge_usearch_index_last_error(
    bluge_usearch_index *handle,
    uint8_t *output,
    size_t capacity);

#ifdef __cplusplus
}
#endif

#endif
