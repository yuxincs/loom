// Local Git check. Never send data to a provider or log filenames or matches.
import { isUtf8 } from "node:buffer";
import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import { lstatSync, readFileSync } from "node:fs";

// Pin bytes as well as paths. Accidentally replacing a fictional upload with a
// real scan must fail even though Git already knows the fixture's filename.
const assets = new Map([
  ["e2e/testdata/bicycle.pdf", "910adc0047398335cfb6d33255e097ae7cf02e5f23f28698a0ae1eac719d44ec"],
  ["e2e/testdata/hotel.jpg", "c1af6d5f11aad09ab23836a9dc5e58fc540d0710ffcc320ac9f23206e0ef8e72"],
  ["e2e/testdata/january.png", "c1be947694c530faf92c1c0324af39b082cabc78e7036a64d950053528c7f37d"],
  ["e2e/testdata/ledger.pdf", "4b5307461c0b21f5f71b8eeabd28340a0193bfb2f82755fd7689ab456ca2e6eb"],
  ["e2e/testdata/march.pdf", "2f8ddd4c93afce14d4423c6462c81547b48f395871c06b7c5d6c2b6a43422e3c"],
  ["e2e/testdata/search/fieldwork/fcamera.jpg", "ac05d97e1e053441ff08b7f406ab996a3a45beebf065a45bf8141ac2453f86b3"],
  ["e2e/testdata/search/fieldwork/fglasseast.pdf", "75078d6da69dc9e18def07e778495782cea47e8d0e6b958922d2ae93a878f0ba"],
  ["e2e/testdata/search/fieldwork/flinterna.pdf", "4011509b8ec2570ce8e19b94bb180aea20c62fe977f346e3134c3046d299c8cf"],
  ["e2e/testdata/search/fieldwork/fmaploan.jpg", "2eea1238a77fa56e9c1d3dda63fa5be1a4e707d138d92323db178b624c972f37"],
  ["e2e/testdata/search/fieldwork/fmapreturn.png", "5346dc22d9c34ca3ee783acb7f63a3a0ececb9049f0f762c42e9b71cdb333d05"],
  ["e2e/testdata/search/fieldwork/fminutes.pdf", "86844350d484ae2a601643a53bf9d2101782c1f14e4fca12744bb0f1c3a4a2f5"],
  ["e2e/testdata/search/fieldwork/fplates.pdf", "63adcffbafabd8251deb2449da87eb83e7c349d2e429f69001bf3e5a010300be"],
  ["e2e/testdata/search/fieldwork/fribbon.pdf", "e6e3c8b136e90c7074b8c6494f02e8128eb187fcb1a850a9ea4571c72b91c92c"],
  ["e2e/testdata/search/fieldwork/fstation.png", "9f1674b9a7c2cad2817946330b486b07049460c6dc52b9f4afad5b9eeb54ef72"],
  ["e2e/testdata/search/fieldwork/ftidebook.pdf", "06c861befa871a4e5bfb6e68cb3ae042ef136b47cceb3dd5d5252fd344396800"],
  ["e2e/testdata/search/household/hbidtank.pdf", "43a79f8e8cbe8a6b66aa5b43749e7d63936e64e26ebc703457cf15b272a36e6c"],
  ["e2e/testdata/search/household/hpaidtank.pdf", "7d733ce8f91a2821e11da7f7b1e79d1a461265621a104ceb91db3a05171ed714"],
  ["e2e/testdata/search/household/hraincare.pdf", "446cf7f05a507c3a99a23e848cf87f9f94cbc1253a8918448473e24cfcff8570"],
  ["e2e/testdata/search/household/htinbird.jpg", "fc67d51e2c57d74ca6979ce834eb06d36f1f7afdbb6e71ab52a2631963110977"],
  ["e2e/testdata/search/household/hwater04.pdf", "43a2fe4361a2fa2816bc9b82e435a1aed7f95cd13d9e06f7eac42c4b27777311"],
  ["e2e/testdata/search/household/hwater05.pdf", "1df372705ea16661d3398a9038ace4b1f73c60a19b4ef9087b05f7de95b3968c"],
  ["e2e/testdata/search/household/hwater06.pdf", "444dc88551a5d4d398383727e8457ed9a0c4f24295da20becc490a5fade82c22"],
  ["e2e/testdata/search/journeys/jcanal.png", "d37f0d35399e6b00dabbdf3d3a3257b4eade6397c3475b57ebf3276b06201624"],
  ["e2e/testdata/search/journeys/jexpenses.pdf", "14c5b81f3fa260e006ec138338e974a6af590fe6c702778abaf6a7f6dcd23f7f"],
  ["e2e/testdata/search/journeys/jhirecar.pdf", "24a7ecb5e5ec172bcb7544ed317a7afb844f918f1f4596904fbb48dbccfc1707"],
  ["e2e/testdata/search/journeys/jinnbill.pdf", "0b2a5bca8cf40510d907747167f55f8e8e7a12dc05f72346dea186e30de7387c"],
  ["e2e/testdata/search/journeys/joutbound.pdf", "3e5c38416205520b4987a6a8a9b8b98c6b654734022abdb57e0a4f1a0143884f"],
  ["e2e/testdata/search/journeys/jrebate.jpg", "76128991e0fbd91540882776f09f9e19d8f45c9212ef8ddf1352ffdd9481b4c1"],
  ["e2e/testdata/search/journeys/jretimed.png", "3a57e1829c798cf649eb76d6c37544f5105e290cc18b8974cf837fa9eeb2f3de"],
  ["ios/Loom/Assets.xcassets/AppIcon.appiconset/AppIcon.png", "c5e436bc117cee28fc45581541701e5c377952d9f7eb1e402a23b2ab169935a9"],
]);

const sensitive = [
  ["private key", /-----BEGIN (?:[A-Z0-9 ]+ )?PRIVATE KEY(?: BLOCK)?-----/],
  ["device token", /\bloom_[a-f0-9]{64}\b/i],
  ["provider token", /\b(?:gh[pousr]_|github_pat_|hf_|sk-|xox[baprs]-|AKIA|ASIA|AIza|glpat-|npm_|pypi-)[A-Za-z0-9_-]{16,}/],
  ["authorization", /\b(?:Authorization:[ \t]*(?:Bearer|Basic)|X-API-Key:)[ \t]+[A-Za-z0-9._~+/-]{8,}|\bBearer[ \t]+[A-Za-z0-9._~+/-]{16,}|\beyJ[\w-]{8,}\.[\w-]{8,}\.[\w-]{8,}/i],
  ["credential in URL", /\b[a-z][a-z0-9+.-]{0,30}:\/\/(?:[\w.!%+~-]*:[^/\s"'@]+|[\w.%+~-]{12,})@|[?&](?:api_?key|access_token|token|x-amz-signature)=[\w.+%~-]{8,}/i],
  ["credential assignment", /(?:\b|_)(?:api[_-]?key|access[_-]?token|token|password|passwd|secret|passphrase)["']?\s*[:=]\s*["'](?!synthetic-key["'])[^"'\r\n]{8,}["']/i],
  ["environment secret", /^[ \t]*(?:export[ \t]+)?[A-Z0-9_]*(?:API_KEY|TOKEN|PASSWORD|SECRET|ACCESS_KEY_ID|SECRET_ACCESS_KEY)\s*=\s*[\w.+/=-]{6,}/m],
  ["YAML provider key", /^[ \t]*api_key:[ \t]+[^\s#'"]{6,}/m],
  ["local user path", /\/(?:Users|home)\/[\w.-]+\/|[A-Z]:\\+Users\\+[\w.-]+\\+/i],
  ["personal identifier", /(?<![\d-])\d{3}-\d{2}-\d{4}(?![\d-])/],
  ["library dump", /^\s*INSERT INTO "?(?:documents|document_chunks|device_tokens)"? VALUES\s*\(\s*\d+/im],
  ["embedded file", /(?:JVBERi0|iVBORw0KGgo|\/9j\/|U1FMaXRlIGZvcm1hdCAz)[a-zA-Z0-9+/]{1024}/],
];

// Check record shapes, not schema property names or embedded OpenAPI examples.
function documentExport(text) {
  if (!/^\s*[\[{]/.test(text)) return false;
  let data;
  try {
    data = JSON.parse(text);
  } catch {
    return false;
  }
  function exported(row) {
    if (Array.isArray(row)) return row.some(exported);
    if (!row || typeof row !== "object") return false;
    return "original_file_name" in row || "archived_file_name" in row || "archive_serial_number" in row ||
      "detail_revision" in row || "raw_documents" in row || Array.isArray(row.page_ranges) ||
      ("title" in row && ("content" in row || "markdown" in row)) ||
      ("query" in row && ("positive_ids" in row || "qrels" in row)) ||
      ("document_types" in row && "tags" in row) ||
      [row.document, row.documents, row.results, row.items].some(exported);
  }
  return exported(data);
}

function inspect(file, bytes) {
  if (assets.has(file)) {
    if (createHash("sha256").update(bytes).digest("hex") !== assets.get(file))
      return "changed fixture or icon";
    return;
  }
  if (bytes.includes(0) || !isUtf8(bytes) || /^\s*%PDF-/m.test(bytes.toString("latin1", 0, 1024)))
    return "unreviewed binary or document";
  const text = bytes.toString("utf8");
  if (documentExport(text)) return "document export";
  for (const [kind, pattern] of sensitive) {
    if (pattern.test(text) || pattern.test(file)) return kind;
  }
}

function git(args, input) {
  return execFileSync("git", args, {
    input, maxBuffer: 64 * 1024 * 1024, stdio: ["pipe", "pipe", "pipe"],
    env: { ...process.env, GIT_NO_LAZY_FETCH: "1", GIT_NO_REPLACE_OBJECTS: "1" },
  });
}

function list(...args) {
  return git(["ls-files", "-z", ...args]).toString().split("\0").filter(Boolean);
}

// Read blobs by their index IDs, including partially staged files. A working
// copy edited after git add must have no influence on the content check.
function* index() {
  const entries = list("--stage").map(row => {
    const tab = row.indexOf("\t");
    const [mode, oid, stage] = row.slice(0, tab).split(" ");
    if (stage !== "0") throw new Error();
    return { mode, oid, file: row.slice(tab + 1) };
  });
  for (let i = 0; i < entries.length; i += 64) {
    const batch = entries.slice(i, i + 64);
    const data = git(["cat-file", "--batch"], batch.map(e => e.oid + "\n").join(""));
    let offset = 0;
    for (const { mode, oid, file } of batch) {
      const end = data.indexOf(10, offset);
      const [id, type, size] = data.toString("ascii", offset, end).split(" ");
      if (id !== oid || type !== "blob" || !/^\d+$/.test(size)) throw new Error();
      offset = end + 1 + Number(size);
      if (data[offset] !== 10) throw new Error();
      yield [file, mode.startsWith("100") ? data.subarray(end + 1, offset) : null];
      offset++;
    }
  }
}

function* worktree() {
  for (const file of list("--cached", "--others", "--exclude-standard")) {
    const stat = lstatSync(file, { throwIfNoEntry: false });
    if (stat) yield [file, stat.isFile() ? readFileSync(file) : null];
  }
}

function check() {
  const mode = process.argv[2];
  if (mode !== "--cached" && mode !== "--worktree") throw new Error();
  if (git(["rev-parse", "--show-prefix"]).toString().trim()) throw new Error();
  // Reject forced additions before loading any potentially large or private blobs.
  // A renamed fixture may be gone from disk but still present in the old index.
  // Check every indexed path at commit time, including missing working copies.
  const ignored = list("--cached", "--ignored", "--exclude-per-directory=.gitignore")
    .filter(file => mode === "--cached" || lstatSync(file, { throwIfNoEntry: false }));
  if (ignored.length) {
    console.error("Loom privacy check: ignored files in index", ignored.length);
    process.exitCode = 1;
    return;
  }
  const issues = new Map();
  let total = 0;
  for (const [file, bytes] of mode === "--cached" ? index() : worktree()) {
    total++;
    const problem = bytes ? inspect(file, bytes) : "symbolic link";
    if (problem) issues.set(problem, (issues.get(problem) ?? 0) + 1);
  }
  if (issues.size) {
    for (const [kind, count] of issues) console.error("Loom privacy check:", kind, count);
    console.error("Review the files locally and unstage private material before committing.");
    process.exitCode = 1;
  } else if (mode === "--worktree") {
    console.log("Loom privacy check passed for", total, "eligible files.");
  }
}

try {
  check();
} catch {
  // Git and filesystem errors can contain private paths or raw blob bytes.
  console.error("Loom privacy check could not finish. Run node script/check-privacy.mjs --cached or --worktree from the repository root.");
  process.exitCode = 1;
}
