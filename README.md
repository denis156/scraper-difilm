# scraper-difilm

Backend "scraper" untuk DiFilm. Mendukung tiga provider: **vidlink.pro**
(default), **vidsrc** (`vidsrc2.ru`), dan **vidrock** (`vidrock.to`), dipilih
manual lewat query `?provider=vidlink|vidsrc|vidrock`.
Ditulis dengan Go (stdlib `net/http` + `golang.org/x/crypto` + `wazero` untuk
dekripsi WASM per-respons), tanpa browser headless, database, atau Redis — cocok
untuk VPS 1 vCPU / 1 GB RAM.

## Fitur

- `GET /api/v1/movie/{tmdbId}` dan `GET /api/v1/tv/{tmdbId}/seasons/{s}/episodes/{e}`
  dengan query opsional `?provider=vidlink` (default), `?provider=vidsrc`,
  atau `?provider=vidrock`, serta `?lang=<kode TMDB>` (mis. `ja`) untuk
  memprioritaskan sumber berbahasa asli (dipakai Provider 3 / Vidrock)
- Auth API key (`X-API-Key` atau `Authorization: Bearer`) untuk endpoint API
- Cache in-memory + singleflight (error tidak di-cache), header `X-Cache: HIT|MISS`
- URL stream/subtitle bertanda tangan HMAC-SHA256 dan kedaluwarsa
  (`/stream/{token}`, `/subtitle/{token}`) sehingga bisa dipakai langsung oleh
  `<video>` / hls.js tanpa mengirim API key
- Proxy MP4 dengan dukungan `Range` (206 Partial Content, seek lancar)
- Rewrite playlist HLS: varian, segmen, `#EXT-X-KEY`, `#EXT-X-MAP`, audio/subtitle
  rendition di-resolve dan ditandatangani ulang
- Subtitle selalu disajikan sebagai WebVTT (SRT dikonversi otomatis)
- Proteksi SSRF di lapisan dial (menolak loopback/private/link-local/CGNAT/dll.),
  batas redirect 5 hop, validasi ketat URL & header
- CORS untuk origin yang dikonfigurasi, graceful shutdown, log JSON (`slog`)

## Menjalankan lokal

Butuh Go 1.26+ (dikembangkan dengan 1.27).

```sh
cp .env.example .env
# isi SCRAPER_API_KEY (minimal 16 karakter)
set -a; source .env; set +a
make run
```

Atau build:

```sh
make build        # bin/scraper-difilm (macOS/arm64)
make test         # go test ./...
make vet          # go vet ./...
```

Contoh panggilan:

```sh
curl -H "X-API-Key: $SCRAPER_API_KEY" \
  http://localhost:8080/api/v1/movie/155

curl -H "Authorization: Bearer $SCRAPER_API_KEY" \
  http://localhost:8080/api/v1/tv/1396/seasons/1/episodes/2

# Provider kedua (vidsrc)
curl -H "X-API-Key: $SCRAPER_API_KEY" \
  "http://localhost:8080/api/v1/movie/550?provider=vidsrc"

# Provider ketiga (vidrock), prioritaskan sumber berbahasa asli (Jepang)
curl -H "X-API-Key: $SCRAPER_API_KEY" \
  "http://localhost:8080/api/v1/movie/129?provider=vidrock&lang=ja"
```

## Konfigurasi

Semua lewat environment variable (lihat `.env.example`).

| Variabel | Default | Keterangan |
| --- | --- | --- |
| `PORT` | `8080` | Port HTTP |
| `SCRAPER_API_KEY` | — (wajib) | Minimal 16 karakter; dipakai DiFilm server |
| `STREAM_SIGNING_KEY` | turunan dari API key | Kunci HMAC untuk token stream/subtitle (min 16) |
| `PUBLIC_BASE_URL` | kosong | Origin publik scraper, mis. `https://scraper.example.com`. Jika kosong, URL stream/subtitle dikembalikan relatif (`/stream/...`) |
| `ALLOWED_ORIGINS` | kosong | Origin browser yang diizinkan CORS, pisahkan koma. Tidak boleh `*` |
| `CACHE_TTL` | `10m` | Umur cache hasil provider (10s–24h) |
| `PROVIDER_TIMEOUT` | `12s` | Timeout panggilan API provider (1s–60s) |
| `STREAM_URL_TTL` | `6h` | Umur URL stream/subtitle bertanda tangan (1m–24h) |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `VIDLINK_BASE_URL` | `https://vidlink.pro` | Override origin Vidlink |
| `VIDSRC_BASE_URL` | `https://vidsrc2.ru` | Override origin Vidsrc |
| `VIDROCK_BASE_URL` | `https://vidrock.to` | Override origin Vidrock |

## Format respons API

`GET /api/v1/movie/{tmdbId}`:

```json
{
  "provider": "vidlink",
  "type": "movie",
  "tmdbId": 155,
  "sourceId": "mwVault",
  "sources": [
    {
      "url": "https://scraper.example.com/stream/eyJrIjoi...",
      "type": "mp4",
      "quality": "1080p",
      "codec": "hevc",
      "sizeBytes": 971139320,
      "proxied": true
    }
  ],
  "subtitles": [],
  "embed": {
    "type": "iframe",
    "url": "https://vidlink.pro/movie/155"
  }
}
```

- `sources` diurutkan dari kualitas tertinggi; sumber bisa membawa field
  opsional `language` (nama bahasa dari provider). `proxied: false` berarti URL
  upstream dipakai langsung oleh player (tanpa header tambahan).
- `sources` bisa kosong (`[]`) sementara `embed` tetap terisi — misalnya saat
  Vidlink hanya mengembalikan URL decoy/DASH. Player sebaiknya memakai `embed`
  sebagai fallback.
- `subtitles` saat ini selalu `[]`: caption dari provider Vidlink sengaja tidak
  diambil. Endpoint `/subtitle/{token}` (SRT → WebVTT) tetap disediakan untuk
  sumber subtitle internal nanti.
- Error selalu berbentuk `{"error":{"code":"...","message":"..."}}`.

Status error penting: `400` parameter tidak valid / `invalid_provider`,
`401` API key salah/hilang, `404 no_sources`, `502 provider_error`,
`504 provider_timeout`, `403 invalid_token`/`expired_token` untuk URL
stream/subtitle.

## Cara kerja provider Vidlink

1. Token API dibuat dengan XSalsa20-Poly1305 (`secretbox`, nonce 24 byte nol)
   atas `id + uint64be(unixNow + 480)`, lalu base64url. Key publik diambil dari
   perilaku web player Vidlink (bukan rahasia).
2. Request:
   - movie: `GET {base}/api/b/movie/{token}?multiLang=1`
   - tv: `GET {base}/api/b/tv/{token}/{season}/{episode}?multiLang=1`
   - header: User-Agent browser, `Origin`, `Referer`, `X-Playback-Environment: standard`
3. Respons `stream.qualities` diubah menjadi `sources`. URL decoy
   (`fzmovies.net` / `fzmovies.cms`, atau path `.htm`/`.html`) dibuang.
   Tipe DASH dilewati (proxy belum menangani MPD); HLS didukung.
4. Kualitas MP4 yang bertanda `requiresProxy` atau membawa `headers` (mis.
   `Origin`/`Referer` CDN) ditandatangani dan dilewatkan lewat `/stream`.
   Kualitas MP4 biasa dikembalikan sebagai URL langsung.
5. `stream.captions` sengaja diabaikan sehingga `subtitles` selalu `[]`.
   Endpoint `/subtitle/{token}` tetap tersedia untuk subtitle milik sendiri
   (mengambil SRT/VTT upstream maks 4 MiB dan mengonversi SRT → WebVTT).
6. Retry 1x untuk HTTP 429/5xx; error 4xx lain langsung dikembalikan.

## Cara kerja provider Vidsrc

1. Ambil halaman embed `vidsrc2.ru`, cari endpoint `vs_src.php`, panggil untuk
   mendapatkan URL halaman landing dalam (`window.CFG`), lalu buka halaman
   player (`window.CONFIG`) untuk endpoint stream API dan `apiToken`
   (sekali pakai; retry 1x dengan memuat ulang player bila `403`).
2. Panggil stream API dengan `stream_urls&api_token=...`; respons berisi
   `stream_urls` terenkripsi dan `vs.wasm_url` yang berubah per respons.
   WASM decryptor dijalankan dengan `wazero` (tanpa browser) untuk memperoleh
   daftar URL HLS `/plp/...`.
3. Tiap host stream memanggil `/generate.php?api_token=<gen_token>` untuk
   token playback JWT, lalu URL playlist ditandatangani dengan `?token=JWT`.
4. Proxy playlist meneruskan query token ke varian/segmen. Segmen `/staticp/`
   berupa JPEG dengan prefiks foto di depan MPEG-TS; jumlah byte prefiks
   dihitung dari nama file (`parseInt(hex) - parseInt(ck[:7])`) lalu dibuang
   saat streaming dan disajikan sebagai `video/mp2t`.
5. Vidsrc tidak menyediakan subtitle yang dipakai, jadi `subtitles` selalu `[]`.

## Cara kerja provider Vidrock

1. Panggil API JSON `{base}/api/movie/{tmdbId}` atau
   `{base}/api/tv/{tmdbId}/{season}/{episode}` dengan User-Agent browser serta
   `Origin`/`Referer` `{base}/`. Respons berisi peta server bernama (`Nova`,
   `Astra`, `Atlas`, `Lyra`, `Elara`, dst.) dengan `url`, `language`, `flag`,
   `type`; entri dengan `url` kosong dilewati.
2. `url` tiap server adalah base64url AES-256-GCM: 12 byte pertama nonce,
   sisanya ciphertext + tag 16 byte, didekripsi dengan kunci statis dari JS
   player (tanpa WASM/browser).
3. URL hasil dekripsi ditandatangani lewat `/stream` dengan header
   `Origin: {base}` (sebagian host menolak tanpa Origin). Sumber HLS memakai
   playlist proxy; MP4 memakai stream proxy. Tanpa `?lang=`, urutan sumber
   mengikuti nama server. Bila `?lang=` cocok dengan `language` salah satu
   server (mis. `ja` → `Japanese`), sumber itu dipindah ke urutan pertama
   sehingga default memutar bahasa asli; sumber lain tetap tersedia di daftar
   kualitas. Field `language` pada source dan label kualitas ikut diisi
   (mis. `Vega · Japanese`; tanpa prefiks `auto`).
4. Proxy segmen menormalkan segmen yang menyamar sebagai gambar: MPEG-TS yang
   dibungkus PNG berisi chunk `tsDa` diekstrak isinya, dan file `.jpg`/`.png`
   berisi TS mentah (`0x47`) disajikan sebagai `video/mp2t`.
5. Semua sumber non-kosong dikembalikan tanpa probe tambahan (sama seperti
   player Vidrock); `subtitles` selalu `[]` dan `embed` menunjuk halaman embed
   Vidrock.

## Keamanan

- **API key** hanya untuk `/api/v1/...`; dibandingkan dalam waktu konstan
  (SHA-256 + `hmac.Equal`/`subtle`).
- **URL stream/subtitle** memakai token `base64url(claims).base64url(hmac)`
  dengan masa berlaku; claims berisi URL upstream dan header yang diizinkan.
  Token bersifat *signed*, bukan *encrypted* — jangan pernah menaruh cookie
  atau kredensial di header yang diteruskan provider.
- Header terlarang tidak pernah disimpan/diteruskan: `Cookie`, `Authorization`,
  `Host`, `Range`, `Accept-Encoding`, hop-by-hop headers, dll.
- **SSRF**: semua koneksi outbound lewat `httpx.NewClient()` yang memeriksa IP
  hasil resolve pada saat dial; alamat private/loopback/link-local/CGNAT/
  dokumentasi/benchmark diblokir, termasuk IPv4-mapped IPv6. Redirect dibatasi
  5 hop dan hanya http(s). `PUBLIC_BASE_URL`/`VIDLINK_BASE_URL`/`VIDSRC_BASE_URL`/
  `VIDROCK_BASE_URL` harus origin tanpa path.
- Log tidak pernah mencatat token stream/subtitle; hanya host/route/status.
- Catatan: jika environment memakai `HTTP_PROXY`, koneksi menuju proxy juga
  melewati pemeriksaan IP (proxy lokal akan ditolak). Di VPS produksi biasanya
  tidak ada proxy.

## Deploy ke VPS (Debian 12)

```sh
# Di Mac: cross-compile
make build-linux          # atau build-linux-arm64

# Di VPS
sudo useradd --system --no-create-home --shell /usr/sbin/nologin scraper
sudo install -m 0755 scraper-difilm-linux-amd64 /usr/local/bin/scraper-difilm
sudo install -d -m 0750 -o root -g scraper /etc/scraper-difilm
sudo install -m 0640 -o root -g scraper .env.example /etc/scraper-difilm/env
sudo nano /etc/scraper-difilm/env   # isi SCRAPER_API_KEY, PUBLIC_BASE_URL, ALLOWED_ORIGINS
sudo install -m 0644 deploy/scraper-difilm.service /etc/systemd/system/scraper-difilm.service
sudo systemctl daemon-reload
sudo systemctl enable --now scraper-difilm
systemctl status scraper-difilm
curl http://127.0.0.1:8080/healthz
```

Unit systemd sudah membatasi `GOMEMLIMIT=200MiB`, `MemoryMax=256M`, user non-root,
dan hardening filesystem. Service hanya listen di localhost bila di-reverse-proxy;
tutup port 8080 di firewall.

Contoh Caddy (`/etc/caddy/Caddyfile`) untuk HTTPS otomatis + streaming tanpa buffer:

```caddyfile
scraper.example.com {
    reverse_proxy 127.0.0.1:8080 {
        flush_interval -1
    }
}
```

Alternatif tanpa membuka port: Cloudflare Tunnel ke `http://127.0.0.1:8080`.
Set `PUBLIC_BASE_URL=https://scraper.example.com` dan
`ALLOWED_ORIGINS=https://difilm.example` (atau origin dev yang dipakai).

## Batasan saat ini

- Provider dipilih manual (`vidlink` / `vidsrc` / `vidrock`); tidak ada
  fallback otomatis.
  Provider baru ditambahkan sebagai paket `internal/provider/<nama>` yang
  mengimplementasikan `provider.Provider`, tanpa mengubah layer server.
- DASH/MPD belum di-proxy (sumber DASH dilewati, pakai `embed`).
- Sumber `requiresProxy: true` dengan `headers` kosong kadang sudah kedaluwarsa
  di sisi Vidlink; proxy tetap mencobanya (best-effort) dan `embed` tersedia
  sebagai fallback.
- Cache in-memory: satu instance. Untuk multi-instance nanti perlu cache
  bersama (Redis) atau cukup sticky routing.
- Belum ada rate limit aplikasi; pasang di Caddy/Cloudflare atau tambahkan
  middleware bila perlu.
- Integrasi ke DiFilm (Worker `server/index.ts`, route `/watch`, player
  hls.js) adalah langkah berikutnya setelah provider kedua ditambahkan.

## Struktur

```
cmd/server/                  entrypoint + graceful shutdown
internal/config/             parsing & validasi env
internal/cache/              TTL cache + singleflight generik
internal/httpx/              HTTP client outbound + proteksi SSRF
internal/provider/           kontrak Provider/Source/Subtitle/Embed
internal/provider/vidlink/   token secretbox + klien API Vidlink
internal/provider/vidsrc/    alur HTTP vidsrc + dekripsi WASM (wazero)
internal/provider/vidrock/   API vidrock + dekripsi AES-256-GCM URL sumber
internal/stream/             signer HMAC, linker, proxy MP4/HLS, SRT→VTT
internal/server/             routing, auth, CORS, cache, log, recovery
deploy/                      unit systemd
```
