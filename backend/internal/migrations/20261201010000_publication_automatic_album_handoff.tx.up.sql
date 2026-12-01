ALTER TABLE public.publication_automatic_album
    ADD COLUMN album_delivery uuid NOT NULL,
    ADD COLUMN discography_owner uuid;
