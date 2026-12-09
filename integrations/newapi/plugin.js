export const meta = {
  apiVersion: 1,
  key: "higgsfield2api",
  name: "Higgsfield2API",
  version: "1.0.1",
  author: { name: "higgsfield2api" },
  description: { en: "Generate videos on a self-hosted Higgsfield gateway", zh: "通过自建 Higgsfield 网关生成视频" },
  models: ["seedance_2_5", "seedance_2_0", "kling3_0_turbo"],
  fetchMode: "per_task",
  protocols: ["openai_video"],
  usageSchema: {
    requests: { type: "number", unit: "count", description: { en: "Video request unit price", zh: "视频任务单价" } },
    seconds: { type: "number", unit: "second", description: { en: "Video generation unit price", zh: "视频生成单价" } },
  },
  usageExamples: [
    { label: "5s", facts: { requests: 1, seconds: 5 } },
    { label: "10s", facts: { requests: 1, seconds: 10 } },
  ],
};

const fields = ["model", "prompt", "seconds", "size"];
// Keep the original 1.5 duration for idempotent replays by existing channels.
// The gateway refuses new submissions for that retired model.
const defaultSeconds = { seedance1_5: 4, seedance_2_0: 4, seedance_2_5: 4, kling3_0_turbo: 5 };

function duration(value) {
  if (typeof value !== "number" && typeof value !== "string") return 0;
  const numeric = Number(value);
  return Number.isSafeInteger(numeric) && numeric > 0 ? numeric : 0;
}

function decodeRequest(ctx) {
  const body = ctx.body;
  const request = {};
  if (body.kind === "json") {
    if (!body.value || typeof body.value !== "object" || Array.isArray(body.value)) throw new Error("expected a JSON object");
    for (const key of Object.keys(body.value)) {
      if (!fields.includes(key)) throw new Error("unsupported field: " + key);
      request[key] = body.value[key];
    }
  } else if (body.kind === "multipart") {
    for (const key of Object.keys(body.fields || {})) {
      if (!fields.includes(key)) throw new Error("unsupported field: " + key);
      if (body.fields[key].length !== 1) throw new Error("duplicate field: " + key);
      request[key] = body.fields[key][0];
    }
    const files = body.files || [];
    if (files.length > 1 || (files.length && files[0].field !== "input_reference")) {
      throw new Error("expected a single input_reference file");
    }
  } else {
    throw new Error("expected JSON or multipart form data");
  }
  if (typeof request.prompt !== "string" || !request.prompt.trim()) throw new Error("prompt is required");
  if (request.seconds !== undefined) {
    if (!duration(request.seconds)) throw new Error("seconds must be a positive integer");
    request.seconds = String(duration(request.seconds));
  }
  request.model = ctx.model || request.model || "seedance_2_5";
  const hasFile = body.kind === "multipart" && (body.files || []).length === 1;
  return { kind: "submit", model: request.model, action: hasFile ? "image_to_video" : "text_to_video", requestBody: request };
}

export const protocols = {
  openai_video: {
    decodeRequest,
    render(ctx, task) {
      const data = task.data || {};
      const video = {};
      for (const field of ["seconds", "size", "error"]) {
        if (data[field] !== undefined) video[field] = data[field];
      }
      // New API supplies its public ID, model, status and timestamps.
      return video;
    },
  },
};

function url(ctx, taskId) {
  const collection = ctx.baseUrl.replace(/\/+$/, "") + "/v1/videos";
  return taskId ? collection + "/" + encodeURIComponent(taskId) : collection;
}

function headers(ctx) {
  return { Authorization: "Bearer " + ctx.apiKey };
}

function requestSeconds(ctx) {
  const model = ctx.upstreamModel || ctx.model || ctx.requestBody.model || "seedance_2_5";
  const seconds = ctx.requestBody.seconds === undefined ? defaultSeconds[model] : ctx.requestBody.seconds;
  if (!duration(seconds)) throw new Error("seconds must be a positive integer");
  return duration(seconds);
}

export function buildSubmitRequest(ctx) {
  const request = Object.assign({}, ctx.requestBody, { model: ctx.upstreamModel || ctx.model || ctx.requestBody.model || "seedance_2_5" });
  request.seconds = String(requestSeconds(ctx));
  const descriptor = { url: url(ctx), method: "POST", headers: headers(ctx) };
  if (ctx.publicTaskId) descriptor.headers["Idempotency-Key"] = "newapi-" + ctx.publicTaskId;
  if ((ctx.files || []).length) {
    const file = ctx.files[0];
    if (ctx.files.length !== 1 || file.field !== "input_reference") throw new Error("expected a single input_reference file");
    descriptor.bodyType = "multipart";
    descriptor.parts = Object.keys(request).map(key => ({ name: key, value: String(request[key]) }));
    descriptor.parts.push({ name: file.field, fileRef: file.ref, filename: file.filename });
  } else {
    descriptor.headers["Content-Type"] = "application/json";
    descriptor.body = request;
  }
  return descriptor;
}

export function parseSubmitResponse(ctx, response) {
  const video = response.body || {};
  if (typeof video.id !== "string" || !video.id) throw new Error("missing gateway video id");
  return { taskId: video.id, taskData: video };
}

export function buildQueryRequest(ctx) {
  return { method: "GET", url: url(ctx, ctx.taskId), headers: headers(ctx) };
}

export function parseTaskResult(ctx, video) {
  switch (video.status) {
    case "queued": return { status: "QUEUED" };
    case "in_progress": {
      const result = { status: "IN_PROGRESS" };
      const progress = Number(video.progress);
      if (progress > 0 && progress < 100) result.progress = Math.floor(progress) + "%";
      return result;
    }
    case "completed": return { status: "SUCCESS" };
    case "failed": return { status: "FAILURE", reason: (video.error || {}).message || "Video generation failed" };
    default: return { status: "UNKNOWN", reason: "Unexpected gateway status" };
  }
}

export function extractUsage(ctx) {
  return { requests: 1, seconds: requestSeconds(ctx) };
}

export function extractUsageOnComplete(task, result, body) {
  const seconds = duration((body || {}).seconds);
  return seconds ? { requests: 1, seconds } : { requests: 1 };
}

export function listArtifacts(task) {
  return task.status === "SUCCESS" ? [{ key: "video", type: "video", mimeType: "video/mp4" }] : [];
}

export function buildContentRequest(ctx) {
  if (ctx.artifactKey !== "video") throw new Error("artifact_not_found");
  return { method: ctx.clientRequest.method, url: url(ctx, ctx.upstreamTaskId) + "/content", headers: headers(ctx) };
}
