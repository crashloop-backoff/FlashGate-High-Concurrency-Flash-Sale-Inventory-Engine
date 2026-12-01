# ADR 0002: Penggunaan Redis Lua Script (`EVALSHA`) untuk Reservasi Atomik

- **Status:** Accepted
- **Tanggal:** 2026-12-01
- **Fase:** Fase 4 (Redis Optimization)

## Konteks
Pada Fase 3 (`STORAGE_MODE=postgres`), `99,15%` permintaan (`236.036` dari `238.039`) yang masuk setelah stok habis tetap membuka transaksi PostgreSQL dan mengantre *row lock*, menghasilkan `p95 latency = 38,57 ms`. Kita membutuhkan *in-memory gatekeeper* yang mampu memeriksa idempotency, mengecek kecukupan stok, dan memotong kuota secara atomik dalam satu kali *round-trip* jaringan.

## Opsi yang Dipertimbangkan
1. **Optimistic Locking (`WATCH` + `MULTI` + `EXEC`):** Membutuhkan minimal 2–3 *network round-trips* dan rentan *retry storm* tinggi saat 200+ VUs memodifikasi key `event:{id}:stock` yang sama secara bersamaan.
2. **Distributed Lock (`SET NX` + `GET` + `DECRBY`):** Menambah latensi *acquire/release lock* dan kompleksitas penanganan *lock expiration* di tengah operasi.
3. **Server-Side Lua Script (`EVALSHA`):** Redis mengeksekusi seluruh skrip Lua secara *single-threaded* dan atomik tanpa interupsi dari klien lain dalam 1 *round-trip*.

## Keputusan
Menggunakan **Redis Lua Script (`EVALSHA`)** dengan pemuatan otomatis (`SCRIPT LOAD` saat startup / fallback `EVAL` jika `NOSCRIPT`).

## Konsekuensi
- **Positif:** Nol *retry loop* di sisi aplikasi Go, latensi penolakan `OUT_OF_STOCK` turun ke sub-milidetik, dan konsistensi pengecekan `idempotency_key` + pemotongan `stock` dijamin atomik.
- **Negatif:** Logika Lua harus dijaga tetap singkat (< 1 ms eksekusi) agar tidak memblokir *event loop* tunggal Redis.
