# Redis + PostgreSQL Failure Modes & Reconciliation

Dokumen ini mendefinisikan skenario kegagalan (*failure modes*) pada arsitektur **Hybrid Redis + PostgreSQL** (`STORAGE_MODE=redis`) serta mekanisme pemulihannya agar jaminan **0% overselling** tetap terjaga.

## 1. Alur Write-Through (Happy Path)
1. **Redis Lua Gatekeeper:** Mengeksekusi skrip Lua atomik untuk memeriksa `idempotency_key`, memvalidasi `stock >= qty`, memotong stok Redis, dan menyimpan `idempotency` cache dengan TTL.
2. **PostgreSQL Durable Commit:** Jika Redis mengembalikan `OK`, aplikasi Go mengeksekusi transaksi SQL (`INSERT INTO orders` dan `UPDATE events SET available_stock = available_stock - qty`).
3. **Compensating Rollback:** Jika transaksi PostgreSQL gagal (timeout/deadlock), Go memanggil skrip Lua kompensasi (`INCRBY` stok Redis dan `DEL` idempotency key) sebelum mengembalikan HTTP `500/503`.

## 2. Matriks Skenario Kegagalan & Mitigasi

| Skenario Kegagalan | Dampak Tanpa Mitigasi | Mekanisme Mitigasi & Pemulihan |
| :--- | :--- | :--- |
| **A. Redis Sukses Potong Stok, Go Crash Sebelum Commit ke Postgres** | *Stock leak* (stok di Redis berkurang, tetapi order tidak tercatat di DB; tiket hilang dari peredaran). | **Background Reconciliation Worker** membandingkan `redis.stock` vs `postgres.available_stock` secara periodik saat trafik landai atau lewat endpoint admin `/v1/admin/events/{id}/sync-stock`. |
| **B. Redis Restart / Eviction (Cold Cache)** | Key stok hilang (`nil`), berisiko menolak user (`409`) padahal stok DB masih ada, atau *overselling* jika di-reinit sembarangan. | **Lazy Hydration dengan Distributed Lock (`SET NX PX`):** Jika key `event:{id}:stock` tidak ada di Redis, satu goroutine mengambil lock singkat, membaca `available_stock` dari PostgreSQL, dan mengisi Redis (`SET NX`). |
| **C. Redis Unreachable / Network Partition** | Seluruh request `POST /v1/orders` gagal dengan `502/503`. | **Fail-Closed Circuit Breaker (Default):** Sistem menolak order baru (`503 Service Unavailable`) dan menaikkan metrik `flashgate_redis_errors_total` daripada membobol PostgreSQL secara tidak terkendali. |
| **D. Divergensi TTL antara Redis dan Sweeper DB** | Order kedaluwarsa di DB sudah dibatalkan oleh *sweeper*, tetapi stok di Redis belum bertambah kembali. | Saat **Background Sweeper** mengubah status `RESERVED -> EXPIRED` di PostgreSQL, worker langsung mengeksekusi `INCRBY event:{id}:stock <qty>` di Redis secara atomik. |
