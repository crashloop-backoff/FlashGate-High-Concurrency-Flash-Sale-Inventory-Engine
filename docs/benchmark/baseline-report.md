# Benchmark Baseline Report — PostgreSQL-Only (Fase 3)

- **Tanggal Eksekusi:** 2026-11-28
- **Arsitektur:** Go 1.23 (`net/http`) + `pgx/v5` (`DB_MAX_CONNS=25`) + PostgreSQL 16 (`STORAGE_MODE=postgres`)
- **Skenario:** `tests/load/ticket-war.js` (Up to 200 VUs, 45 detik, `total_stock = 1.000`)

## 1. Ringkasan Metrik Performa (k6)

| Metrik | Nilai Tercatat | Catatan |
| :--- | :--- | :--- |
| **Total HTTP Requests** | `238.039` (`5.289,65 RPS`) | Durasi total 45s |
| **Functional Checks** | `100.00%` (`238.039 / 238.039`) | Seluruh status 201/200/409 sesuai kontrak |
| **Reserve Sukses (`201`)** | `1.110` (`24,67/s`) | 1.000 stok awal + 110 stok hasil `CANCELLED` |
| **Idempotent Replay (`200`)** | `111` (`2,47/s`) | 0 duplikasi order |
| **Out of Stock (`409`)** | `236.036` (`5.245,14/s`) | Ditolak bersih saat stok = 0 |
| **HTTP `5xx` Server Error** | `0` (`0.00%`) | Tidak ada *panic* atau *connection timeout* |
| **Latency `avg` (All)** | `17,82 ms` | Didominasi antrean transaksi `409` di DB |
| **Latency `p90` (All)** | `33,82 ms` | — |
| **Latency `p95` (All)** | `38,57 ms` | Target optimasi Fase 4 (< 10 ms) |
| **Latency `max` (All)** | `115,97 ms` | Puncak *lock contention* pada baris `events` |

## 2. Audit Correctness & Zero-Overselling (PostgreSQL)

```text
                  id                  | total_stock | available_stock | committed_qty | discrepancy 
--------------------------------------+-------------+-----------------+---------------+-------------
 e32d999b-8c46-41e4-b2a0-f7a0e30134c0 |        1000 |               0 |          1000 |           0
```

| Status | Jumlah Order | Total Qty |
| :--- | :--- | :--- |
| `PAID` | 672 | 672 |
| `RESERVED` | 328 | 328 |
| `CANCELLED` | 110 | 110 |
| **Duplikasi `idempotency_key`** | **0 rows** | **Valid** |

## 3. Analisis Bottleneck (Dasar Arsitektur Fase 4)
1. **PostgreSQL Menanggung Beban Penolakan (`409`):** Sekitar `99,15%` trafik terjadi setelah 1.000 tiket habis terjual. Dalam mode `postgres`, seluruh `236.036` permintaan tersebut tetap mengonsumsi koneksi `pgxpool` dan memulai transaksi database hanya untuk membaca `available_stock = 0`.
2. **Kebutuhan Offloading ke Redis:** Memindahkan gerbang pemeriksaan stok, pemotongan atomik, dan *idempotency* ke **Redis 7 (Lua Script)** pada Fase 4 akan memblokir lonjakan *out-of-stock* di lapisan in-memory sebelum menyentuh PostgreSQL.
