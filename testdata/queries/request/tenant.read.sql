SELECT current_setting('request.jwt.claims', true)::json->>'tenant_id' AS tenant_id
