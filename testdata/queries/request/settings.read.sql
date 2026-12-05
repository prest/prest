SELECT current_setting('request.method', true) AS method,
       current_setting('request.path', true) AS path,
       current_setting('request.headers', true)::json->>'x-tenant' AS tenant,
       current_setting('request.headers', true)::json->>'authorization' AS authorization,
       current_setting('request.jwt.claims', true)::json->'UserInfo'->>'username' AS username
