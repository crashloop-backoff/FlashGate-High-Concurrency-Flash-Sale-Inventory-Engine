-- KEYS[1]: idem:{event_id}:{key}
-- KEYS[2]: event:{event_id}:stock
-- ARGV[1]: quantity
-- Restores Redis stock if key exists and removes idempotency key after failed Postgres commit.

if redis.call("EXISTS", KEYS[2]) == 1 then
    redis.call("INCRBY", KEYS[2], tonumber(ARGV[1]))
end
redis.call("DEL", KEYS[1])
return 1
