// Test fixture: worker entry that disables persistent browser storage before
// the engine starts, forcing the automatic sink's memory fallback.
import "/web/fsend-worker.js";

try {
  Object.defineProperty(self.navigator, "storage", { value: {}, configurable: true });
} catch {}
try {
  Object.defineProperty(self, "indexedDB", { value: undefined, configurable: true });
} catch {
  try {
    self.indexedDB = undefined;
  } catch {}
}
if (self.navigator.storage && typeof self.navigator.storage.getDirectory === "function") {
  throw new Error("no-storage-worker: failed to disable OPFS");
}
if (self.indexedDB) throw new Error("no-storage-worker: failed to disable IndexedDB");
