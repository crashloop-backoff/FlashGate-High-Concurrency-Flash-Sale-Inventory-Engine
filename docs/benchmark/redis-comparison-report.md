# Benchmark Comparison Report — PostgreSQL-Only vs. Hybrid Redis + PostgreSQL (Fase 4)

- **Tanggal Eksekusi:** 2026-12-04
- **Konfigurasi Uji:** `tests/load/ticket-war.js` (Up to 200 VUs, 45 detik, `total_stock = 1.000`)
- **Stack Uji:** Go 1.23+ (`net/http`), Redis 7 (`noeviction` + AOF, `EVALSHA` Lua), PostgreSQL 16 (`pgx/v5`)

## 1. Perbandingan Head-to-Head

| Metrik | Fase 3 (`STORAGE_MODE=postgres`) | Fase 4 (`STORAGE_MODE=redis`) | Perubahan |
| :--- | :--- | :--- | :--- |
| **Total HTTP Requests** | `238.039` | `737.261` | **+209,7%** |
| **Throughput (RPS)** | `5.289,65/s` | `16.383,30/s` | **3,10x lipat** |
| **Functional Checks** | `100.00%` | `100.00%` | Konsisten |
| **Latency `avg`** | `17,82 ms` | `5,63 ms` | **-68,4%** |
| **Latency `p50` (Median)** | `17,29 ms` | `3,44 ms` | **-80,1%** |
| **Latency `p90`** | `33,82 ms` | `12,71 ms` | **-62,4%** |
| **Latency `p95`** | `38,57 ms` | `15,86 ms` | **-58,9%** |
| **Latency `max`** | `115,97 ms` | `84,53 ms` | **-27,1%** |
| **Reserve Sukses (`201`)** | `1.110` (`1.000 + 110 cancel`) | `1.102` (`1.000 + 102 cancel`) | Valid |
| **Idempotent Replay (`200`)** | `111` | `119` | `0` duplikasi |
| **Out of Stock (`409`)** | `236.036` | `735.276` | Diblokir di RAM Redis |
| **HTTP `5xx` & Redis Errors** | `0` | `0` | Zero error |
| **Stock Discrepancy** | `0` | `0` | **Zero Overselling** |

## 2. Audit Konsistensi Dual-Store (Redis vs. PostgreSQL)

```text
Sisa Stok Redis: 0

                  id                  | total_stock | available_stock | committed_qty | discrepancy 
--------------------------------------+-------------+-----------------+---------------+-------------
 7c19194c-752d-4772-9ee6-870132904f55 |        1000 |               0 |          1000 |           0

  status   | order_count | total_qty 
-----------+-------------+-----------
 CANCELLED |         102 |       102
 PAID      |         662 |       662
 RESERVED  |         338 |       338
```

## 3. Kesimpulan Arsitektural
1. **Eliminasi DB Lock Contention:** Pemindahan pengecekan idempotency dan pemotongan kuota ke skrip Lua atomik (`reserve.lua`) menghilangkan kemacetan transaksi pada `99,73%` trafik penolakan (`409`), mendorong throughput menembus **16,38K RPS** pada satu instance container lokal.
2. **Konsistensi Write-Through Terjaga:** Kompensasi `rollback.lua` dan sinkronisasi `release.lua` pada jalur pembatalan memastikan saldo Redis dan PostgreSQL tetap identik (`0` vs `0`) hingga akhir pengujian.
