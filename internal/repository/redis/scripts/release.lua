-- KEYS[1]: event:{event_id}:stock
-- ARGV[1]: quantity
-- Restores Redis stock if key exists when an order is cancelled or expired.

if redis.call("EXISTS", KEYS[1]) == 1 then
    return redis.call("INCRBY", KEYS[1], tonumber(ARGV[1]))
end
return 0
