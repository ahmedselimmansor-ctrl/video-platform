-- Grants search-service read access to the video schema.
--
-- The role itself is created by Terraform (infra/terraform/modules/sql), not
-- here: Flyway runs as the schema owner, which can grant on its own tables but
-- cannot create a Cloud SQL user. That split means this migration has to
-- tolerate the role being absent, which is exactly the case in CI and local
-- development where there is no Terraform-managed instance. A missing role is
-- skipped rather than failing the migration, because a developer's laptop not
-- having a production service account is not an error.
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'video_platform_video_ro') THEN
        RAISE NOTICE 'role video_platform_video_ro not present, skipping read-only grants';
        RETURN;
    END IF;

    EXECUTE 'GRANT CONNECT ON DATABASE ' || quote_ident(current_database())
            || ' TO video_platform_video_ro';
    GRANT USAGE ON SCHEMA public TO video_platform_video_ro;
    GRANT SELECT ON ALL TABLES IN SCHEMA public TO video_platform_video_ro;

    -- Without this, every table a later migration adds is invisible to
    -- search-service until someone remembers to re-grant. The failure shows up
    -- as an empty search index rather than an error, which is the kind of bug
    -- that survives for months.
    ALTER DEFAULT PRIVILEGES IN SCHEMA public
        GRANT SELECT ON TABLES TO video_platform_video_ro;
END
$$;
