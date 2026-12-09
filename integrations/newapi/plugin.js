export const meta = {
  apiVersion: 1,
  key: "higgsfield2api",
  name: "Higgsfield2API",
  version: "1.1.0",
  author: { name: "higgsfield2api" },
  description: { en: "Generate videos on a self-hosted Higgsfield gateway", zh: "通过自建 Higgsfield 网关生成视频" },
  // Rebuild this declaration from the gateway catalog when installing the plugin.
  models: [
    "seedance_2_5", "magi_2", "hf_mult_motion_control", "hf_mult_motion_control_flash",
    "cinematic_studio_3_0", "cinematic_studio_video", "cinematic_studio_video_v2", "marketing_studio_video",
    "higgsfield_preset", "flux_3_video", "flux_3_video_edit", "grok_video_v15",
    "grok_video_v15_lite", "video_background_remover", "voice_change", "dubbing",
    "sync_so", "minimax_hailuo", "minimax_h3", "minimax_h3_max",
    "wan2_6", "seedance_2_0", "seedance_2_0_mini", "seedance_2_5_flash",
    "ad_multiplier", "ad_multiplier_v2", "cinematic_studio_video_4_0", "draw_to_video",
    "reframe", "topaz_hyperion_2_5", "topaz_video", "bytedance_video_upscale",
    "video_upscale", "video_deflicker", "kling2_6", "kling3_0",
    "kling3_0_turbo", "kling4_0", "kling_4_0_flash", "kling_o3_image_reference",
    "kling_o3_flf", "kling_video_edit", "happy_horse_video", "hf_mult_replace_object",
    "hf_mult_replace_object_flash", "intone", "kling3_0_motion_control", "grok_video",
    "gemini_omni_flash_1_1", "gemini_omni_flash_1_2", "cameo", "wan2_7",
    "wan3_0", "wan3_0_prime", "happy_wan", "happy_wan_prime",
    "veo3_1", "veo3_1_lite", "depth_anything_video", "sam_3_video",
    "fps_boost", "cinematic_studio_video_3_5", "marketing_studio_v2_video", "marketing_studio_v2_reference2video",
    "realtor_studio_video", "realtor_studio_video_lite", "videoshop_edit", "videoshop_relight",
    "videoshop_camera_move", "videoshop_genjutsu",
  ],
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

// Prototype members are not native model options and cannot be copied safely.
function copyField(target, key, value) {
  if (["__proto__", "constructor", "prototype"].includes(key)) throw new Error("invalid field name");
  target[key] = value;
}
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
      copyField(request, key, body.value[key]);
    }
  } else if (body.kind === "multipart") {
    for (const key of Object.keys(body.fields || {})) {
      if (body.fields[key].length !== 1) throw new Error("duplicate field: " + key);
      copyField(request, key, body.fields[key][0]);
    }
  } else {
    throw new Error("expected JSON or multipart form data");
  }
  if (request.seconds !== undefined) {
    if (!duration(request.seconds)) throw new Error("seconds must be a positive integer");
    request.seconds = String(duration(request.seconds));
  }
  const native = typeof request.params === "string" ? JSON.parse(request.params) : request.params;
  const selected = ctx.model || request.model || (native && native.model) || "seedance_2_5";
  if (native && native.model !== undefined && request.model === undefined) {
    const options = Object.assign({}, native);
    delete options.model;
    request.params = body.kind === "multipart" ? JSON.stringify(options) : options;
  }
  request.model = selected;
  const hasFile = body.kind === "multipart" && (body.files || []).length > 0;
  return { kind: "submit", model: request.model, action: hasFile || request.medias ? "image_to_video" : "text_to_video", requestBody: request };
}

export const protocols = {
  openai_video: {
    decodeRequest,
    render(ctx, task) {
      const data = task.data || {};
      const video = {};
      for (const field of ["seconds", "size", "error", "draft_id", "mime_type"]) {
        if (data[field] !== undefined) video[field] = data[field];
      }
      const usage = data.usage;
      const validTokens = value => Number.isSafeInteger(value) && value >= 0;
      if (usage && validTokens(usage.completion_tokens)) {
        video.usage = { completion_tokens: usage.completion_tokens };
        // Older tasks may have no saved prompt; do not turn unknown input into zero.
        if (validTokens(usage.prompt_tokens) && validTokens(usage.total_tokens)
            && usage.total_tokens === usage.prompt_tokens + usage.completion_tokens) {
          video.usage.prompt_tokens = usage.prompt_tokens;
          video.usage.total_tokens = usage.total_tokens;
        }
        if (data.usage_source === "estimated") {
          video.usage_source = data.usage_source;
        }
      }
      if (usage && validTokens(usage.prompt_tokens) && usage.completion_tokens === undefined) {
        video.usage = { prompt_tokens: usage.prompt_tokens };
        if (data.usage_source === "estimated") video.usage_source = "estimated";
      }
      // Response token usage is informational; settlement keeps requests/seconds.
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

function legacyVideoRequest(body, files) {
  return Object.keys(body).every(key => ["model", "seconds", "size", "prompt"].includes(key))
    && (files || []).every(file => file.field === "input_reference");
}

function requestSeconds(ctx) {
  const model = ctx.upstreamModel || ctx.model || ctx.requestBody.model || "seedance_2_5";
  const body = ctx.requestBody;
  let params = body.params || {};
  if (typeof params === "string") params = JSON.parse(params);
  if (body.draft_job_id || params.draft_job_id || (model === "seedance_2_5" && (body.mode || params.mode) === "video_edit")) return 0;
  const explicit = body.duration ?? params.duration ?? body.seconds;
  if (explicit !== undefined) {
    const n = Number(explicit);
    return Number.isFinite(n) && n > 0 && n <= 3600 ? n : 0;
  }
  if (legacyVideoRequest(body, ctx.files)) return defaultSeconds[model] || 0;
  return model === "seedance_2_5" ? 5 : 0;
}

export function buildSubmitRequest(ctx) {
  const request = Object.assign({}, ctx.requestBody, { model: ctx.upstreamModel || ctx.model || ctx.requestBody.model || "seedance_2_5" });
  // Preserve the legacy digest without injecting seconds into native requests.
  if (request.seconds === undefined && defaultSeconds[request.model] && legacyVideoRequest(request, ctx.files)) {
    request.seconds = String(defaultSeconds[request.model]);
  }
  const descriptor = { url: url(ctx), method: "POST", headers: headers(ctx) };
  for (const name of Object.keys(ctx.requestHeaders || {})) {
    if (name.toLowerCase() === "x-higgsfield-billing-mode") {
      descriptor.headers["X-Higgsfield-Billing-Mode"] = ctx.requestHeaders[name];
    }
  }
  if (ctx.publicTaskId) descriptor.headers["Idempotency-Key"] = "newapi-" + ctx.publicTaskId;
  if ((ctx.files || []).length) {
    descriptor.bodyType = "multipart";
    descriptor.parts = Object.keys(request).map(key => ({ name: key, value: typeof request[key] === "string" ? request[key] : JSON.stringify(request[key]) }));
    for (const file of ctx.files) {
      descriptor.parts.push({ name: file.field, fileRef: file.ref, filename: file.filename });
    }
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
  const seconds = requestSeconds(ctx);
  return seconds ? { requests: 1, seconds } : { requests: 1 };
}

export function extractUsageOnComplete(task, result, body) {
  const n = Number((body || {}).seconds);
  const seconds = Number.isFinite(n) && n > 0 && n <= 3600 ? n : 0;
  return seconds ? { requests: 1, seconds } : { requests: 1 };
}

export function listArtifacts(task) {
  if (task.status !== "SUCCESS") return [];
  const mime = (task.data || {}).mime_type;
  const mimeType = ["video/quicktime", "video/webm", "application/zip"].includes(mime) ? mime : "video/mp4";
  return [{ key: "video", type: mimeType === "application/zip" ? "file" : "video", mimeType }];
}

export function buildContentRequest(ctx) {
  if (ctx.artifactKey !== "video") throw new Error("artifact_not_found");
  return { method: ctx.clientRequest.method, url: url(ctx, ctx.upstreamTaskId) + "/content", headers: headers(ctx) };
}
