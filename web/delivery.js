// Main-thread delivery for files staged by the worker: copy into a picked
// File System Access directory, or trigger a browser download (zip for
// multiple files/folders).

import { downloadZip } from "./vendor/client-zip.min.js";

function splitPath(p) {
  return String(p).replaceAll("\\", "/").split("/").filter((s) => s && s !== "." && s !== "..");
}

function baseName(p) {
  const parts = splitPath(p);
  return parts[parts.length - 1] || "fsend-received";
}

function triggerDownload(blob, name, mime) {
  const typed = mime && blob.type !== mime ? blob.slice(0, blob.size, mime) : blob;
  const url = URL.createObjectURL(typed);
  const a = document.createElement("a");
  a.href = url;
  a.download = name;
  document.body.appendChild(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 60_000);
}

async function ensureDir(rootHandle, path) {
  let dir = rootHandle;
  for (const segment of splitPath(path)) {
    dir = await dir.getDirectoryHandle(segment, { create: true });
  }
  return dir;
}

async function copyIntoDirectory(rootHandle, path, blob) {
  const parts = splitPath(path);
  const name = parts.pop() || "fsend-received";
  const dir = await ensureDir(rootHandle, parts.join("/"));
  const handle = await dir.getFileHandle(name, { create: true });
  const writable = await handle.createWritable();
  const reader = blob.stream().getReader();
  try {
    for (;;) {
      const { value, done } = await reader.read();
      if (done) break;
      await writable.write(value);
    }
    await writable.close();
  } catch (err) {
    await writable.abort().catch(() => {});
    throw err;
  }
}

export async function deliverFiles({ files, dirs = [], picker = null }) {
  if (!files || !files.length) return;
  if (picker) {
    let handle = null;
    try {
      handle = await picker;
    } catch {
      handle = null;
    }
    if (handle) {
      for (const file of files) {
        await copyIntoDirectory(handle, file.path, file.blob);
      }
      for (const dir of dirs) {
        await ensureDir(handle, dir);
      }
      return;
    }
  }
  if (files.length === 1) {
    const [file] = files;
    triggerDownload(file.blob, baseName(file.path));
    return;
  }
  const entries = files.map((file) => ({
    name: file.path,
    input: file.blob.stream(),
    lastModified: new Date(file.blob.lastModified || Date.now()),
    size: file.blob.size,
  }));
  const zip = await downloadZip(entries).blob();
  triggerDownload(zip, "fsend-download.zip", "application/zip");
}
