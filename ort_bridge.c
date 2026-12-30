#ifdef _WIN32
#include <windows.h>
#include <specstrings.h>
// MinGW's headers don't know every annotation that onnxruntime_c_api.h uses
// (which ones are missing depends on its version)
#ifndef _Check_return_
#define _Check_return_
#endif
#ifndef _Frees_ptr_opt_
#define _Frees_ptr_opt_
#endif
#ifndef _In_
#define _In_
#endif
#ifndef _In_opt_
#define _In_opt_
#endif
#ifndef _In_opt_z_
#define _In_opt_z_
#endif
#ifndef _In_reads_
#define _In_reads_(X)
#endif
#ifndef _In_z_
#define _In_z_
#endif
#ifndef _Inout_
#define _Inout_
#endif
#ifndef _Inout_opt_
#define _Inout_opt_
#endif
#ifndef _Inout_updates_
#define _Inout_updates_(X)
#endif
#ifndef _Inout_updates_all_
#define _Inout_updates_all_(X)
#endif
#ifndef _Out_
#define _Out_
#endif
#ifndef _Out_opt_
#define _Out_opt_
#endif
#ifndef _Out_writes_
#define _Out_writes_(X)
#endif
#ifndef _Out_writes_all_
#define _Out_writes_all_(X)
#endif
#ifndef _Out_writes_bytes_all_
#define _Out_writes_bytes_all_(X)
#endif
#ifndef _Outptr_
#define _Outptr_
#endif
#ifndef _Outptr_result_buffer_maybenull_
#define _Outptr_result_buffer_maybenull_(X)
#endif
#ifndef _Outptr_result_maybenull_
#define _Outptr_result_maybenull_
#endif
#ifndef _Ret_maybenull_
#define _Ret_maybenull_
#endif
#ifndef _Ret_notnull_
#define _Ret_notnull_
#endif
#ifndef _Return_type_success_
#define _Return_type_success_(X)
#endif
#ifndef _Success_
#define _Success_(X)
#endif
#else
#define _GNU_SOURCE
#include <dlfcn.h>
#endif
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include "onnxruntime_c_api.h"
#include "ort_bridge.h"

struct qsp_ort {
  const OrtApi *api;
  OrtEnv *env;
  OrtSession *session;
  OrtMemoryInfo *mem;
};

typedef const OrtApiBase *(ORT_API_CALL *get_base_fn)(void);

// The library comes with sherpa-onnx and is loaded already: just look it up,
// so nothing has to be linked a second time.
static const OrtApi *find_api(void) {
  get_base_fn get = NULL;
#ifdef _WIN32
  HMODULE h = GetModuleHandleA("onnxruntime.dll");
  if (h) get = (get_base_fn)(void *)GetProcAddress(h, "OrtGetApiBase");
#else
  *(void **)(&get) = dlsym(RTLD_DEFAULT, "OrtGetApiBase");
  if (!get) {
#ifdef __APPLE__
    void *h = dlopen("@rpath/libonnxruntime.dylib", RTLD_NOW);
#else
    void *h = dlopen("libonnxruntime.so", RTLD_NOW);
#endif
    if (h) *(void **)(&get) = dlsym(h, "OrtGetApiBase");
  }
#endif
  return get ? get()->GetApi(ORT_API_VERSION) : NULL;
}

// 1 = failed (message in err)
static int bad(const OrtApi *api, OrtStatus *st, char *err, int errlen) {
  if (!st) return 0;
  snprintf(err, errlen, "%s", api->GetErrorMessage(st));
  api->ReleaseStatus(st);
  return 1;
}

void qsp_ort_close(qsp_ort *s) {
  if (!s) return;
  if (s->mem) s->api->ReleaseMemoryInfo(s->mem);
  if (s->session) s->api->ReleaseSession(s->session);
  if (s->env) s->api->ReleaseEnv(s->env);
  free(s);
}

qsp_ort *qsp_ort_open(const char *path, int cuda, int threads, char *err, int errlen) {
  const OrtApi *api = find_api();
  if (!api) {
    snprintf(err, errlen, "ONNX Runtime not found or too old");
    return NULL;
  }
  qsp_ort *s = calloc(1, sizeof *s);
  OrtSessionOptions *o = NULL;
  if (!s) return NULL;
  s->api = api;
  if (bad(api, api->CreateEnv(ORT_LOGGING_LEVEL_ERROR, "qsp", &s->env), err, errlen)) goto fail;
  if (bad(api, api->CreateSessionOptions(&o), err, errlen)) goto fail;
  if (bad(api, api->SetIntraOpNumThreads(o, threads), err, errlen)) goto fail;
  if (cuda) {
    OrtCUDAProviderOptions c;
    memset(&c, 0, sizeof c);
    c.cudnn_conv_algo_search = OrtCudnnConvAlgoSearchDefault;
    c.gpu_mem_limit = SIZE_MAX;
    c.do_copy_in_default_stream = 1;
    if (bad(api, api->SessionOptionsAppendExecutionProvider_CUDA(o, &c), err, errlen)) goto fail;
  }
#ifdef _WIN32
  {
    wchar_t w[4096];
    if (!MultiByteToWideChar(CP_UTF8, 0, path, -1, w, 4096)) {
      snprintf(err, errlen, "model path is too long");
      goto fail;
    }
    if (bad(api, api->CreateSession(s->env, w, o, &s->session), err, errlen)) goto fail;
  }
#else
  if (bad(api, api->CreateSession(s->env, path, o, &s->session), err, errlen)) goto fail;
#endif
  if (bad(api, api->CreateCpuMemoryInfo(OrtArenaAllocator, OrtMemTypeDefault, &s->mem), err, errlen)) goto fail;
  api->ReleaseSessionOptions(o);
  return s;
fail:
  if (o) api->ReleaseSessionOptions(o);
  qsp_ort_close(s);
  return NULL;
}

char *qsp_ort_meta(qsp_ort *s, const char *key) {
  char msg[256], *v = NULL, *out = NULL;
  OrtAllocator *al = NULL;
  OrtModelMetadata *md = NULL;
  if (bad(s->api, s->api->GetAllocatorWithDefaultOptions(&al), msg, sizeof msg)) return NULL;
  if (bad(s->api, s->api->SessionGetModelMetadata(s->session, &md), msg, sizeof msg)) return NULL;
  if (!bad(s->api, s->api->ModelMetadataLookupCustomMetadataMap(md, al, key, &v), msg, sizeof msg) && v) {
    size_t n = strlen(v) + 1;
    out = malloc(n);
    if (out) memcpy(out, v, n);
    bad(s->api, s->api->AllocatorFree(al, v), msg, sizeof msg);
  }
  s->api->ReleaseModelMetadata(md);
  return out;
}

static int copy_out(const OrtApi *api, OrtValue *v, float **out, int64_t *n, char *err, int errlen) {
  OrtTensorTypeAndShapeInfo *info = NULL;
  size_t count = 0;
  float *data = NULL;
  if (bad(api, api->GetTensorTypeAndShape(v, &info), err, errlen)) return 1;
  int f = bad(api, api->GetTensorShapeElementCount(info, &count), err, errlen);
  api->ReleaseTensorTypeAndShapeInfo(info);
  if (f || bad(api, api->GetTensorMutableData(v, (void **)&data), err, errlen)) return 1;
  *out = malloc((count ? count : 1) * sizeof(float));
  if (!*out) {
    snprintf(err, errlen, "out of memory");
    return 1;
  }
  memcpy(*out, data, count * sizeof(float));
  *n = (int64_t)count;
  return 0;
}

int qsp_sortformer_step(qsp_ort *s, float *chunk, int64_t frames, int64_t mels,
                        float *cache, int64_t ncache, float *fifo, int64_t nfifo, int64_t dim,
                        float **preds, int64_t *np, float **embs, int64_t *ne, char *err, int errlen) {
  static const char *in_names[] = {"chunk", "chunk_lengths", "spkcache", "spkcache_lengths", "fifo", "fifo_lengths"};
  static const char *out_names[] = {"spkcache_fifo_chunk_preds", "chunk_pre_encode_embs"};
  const OrtApi *api = s->api;
  OrtValue *in[6] = {0}, *out[2] = {0};
  int64_t one[1] = {1};
  int64_t sc[3] = {1, frames, mels}, ss[3] = {1, ncache, dim}, sf[3] = {1, nfifo, dim};
  int rc = 1;
  *preds = *embs = NULL;
#define FLOATS(i, p, n, shape) \
  if (bad(api, api->CreateTensorWithDataAsOrtValue(s->mem, p, (n) * sizeof(float), shape, 3, \
        ONNX_TENSOR_ELEMENT_DATA_TYPE_FLOAT, &in[i]), err, errlen)) goto done;
#define LENGTH(i, p) \
  if (bad(api, api->CreateTensorWithDataAsOrtValue(s->mem, p, sizeof(int64_t), one, 1, \
        ONNX_TENSOR_ELEMENT_DATA_TYPE_INT64, &in[i]), err, errlen)) goto done;
  FLOATS(0, chunk, frames * mels, sc)
  LENGTH(1, &frames)
  FLOATS(2, cache, ncache * dim, ss)
  LENGTH(3, &ncache)
  FLOATS(4, fifo, nfifo * dim, sf)
  LENGTH(5, &nfifo)
  if (bad(api, api->Run(s->session, NULL, in_names, (const OrtValue *const *)in, 6, out_names, 2, out), err, errlen)) goto done;
  if (copy_out(api, out[0], preds, np, err, errlen) || copy_out(api, out[1], embs, ne, err, errlen)) goto done;
  rc = 0;
done:
  for (int i = 0; i < 6; i++)
    if (in[i]) api->ReleaseValue(in[i]);
  for (int i = 0; i < 2; i++)
    if (out[i]) api->ReleaseValue(out[i]);
  if (rc) {
    free(*preds);
    free(*embs);
    *preds = *embs = NULL;
  }
  return rc;
}
