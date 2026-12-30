// Minimal bridge to ONNX Runtime for models that sherpa-onnx doesn't run yet.
// Uses the ONNX Runtime library that is already loaded with sherpa-onnx.
#ifndef QSP_ORT_BRIDGE_H
#define QSP_ORT_BRIDGE_H
#include <stdint.h>

typedef struct qsp_ort qsp_ort;

// err: buffer for the message. Returns NULL on failure.
qsp_ort *qsp_ort_open(const char *path, int cuda, int threads, char *err, int errlen);
void qsp_ort_close(qsp_ort *s);
// metadata entry of the model (free() it), NULL if missing
char *qsp_ort_meta(qsp_ort *s, const char *key);
// One step of the Sortformer graph. preds and embs are malloc'ed; *np / *ne =
// number of floats. Returns 0 on success.
int qsp_sortformer_step(qsp_ort *s, float *chunk, int64_t frames, int64_t mels,
                        float *cache, int64_t ncache, float *fifo, int64_t nfifo, int64_t dim,
                        float **preds, int64_t *np, float **embs, int64_t *ne, char *err, int errlen);
#endif
