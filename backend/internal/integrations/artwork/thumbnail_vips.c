#include "thumbnail_vips.h"

#include <vips/vips.h>
#include <glib/gstdio.h>
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>

#ifndef O_BINARY
#define O_BINARY 0
#endif

/* A successful lazy thumbnail save is not proof that every source row
 * decoded. Pull the private PNG synchronously, one bounded strip at a time.
 * Leave orientation, resizing and output encoding to the usual pipeline. */
static int check_png_rows(const char *path) {
	VipsImage *image = NULL;
	if (vips_pngload(path, &image, "access", VIPS_ACCESS_SEQUENTIAL,
			"fail_on", VIPS_FAIL_ON_ERROR, NULL) != 0)
		return -1;

	VipsRegion *region = vips_region_new(image);
	int result = -1;
	if (region != NULL) {
		const int width = vips_image_get_width(image);
		const int height = vips_image_get_height(image);
		for (int top = 0; top < height; top += 16) {
			VipsRect strip = { 0, top, width, MIN(16, height - top) };
			if (vips_region_prepare(region, &strip) != 0)
				goto done;
		}
		result = 0;
	}
done:
	VIPS_UNREF(region);
	VIPS_UNREF(image);
	return result;
}

int artwork_vips_thumbnail(const char *input_path, const char *output_path, int max_dimension, int check_png, char *error, size_t error_size) {
	int output_fd = -1;
	int close_result;
	VipsTarget *target = NULL;
	VipsImage *thumbnail = NULL;
	int result = ARTWORK_THUMBNAIL_ERROR;

	/* Go created this private staging file with mode 0600; retain that inode and mode. */
	output_fd = g_open(output_path, O_WRONLY | O_TRUNC | O_BINARY, 0);
	if (output_fd < 0) {
		vips_error("artwork", "unable to open staged output file");
		goto done;
	}
	target = vips_target_new_to_descriptor(output_fd);
	/* The descriptor target duplicates this descriptor during construction. */
	close_result = g_close(output_fd, NULL);
	output_fd = -1;
	if (close_result != TRUE) {
		vips_error("artwork", "unable to close staged output file descriptor");
		goto done;
	}
	if (target == NULL) {
		goto done;
	}

	errno = 0;
	if (check_png && check_png_rows(input_path) != 0)
		goto failed;
	errno = 0;
	if (vips_thumbnail(input_path, &thumbnail, max_dimension,
		"height", max_dimension,
		"size", VIPS_SIZE_DOWN,
		"no_rotate", TRUE,
		"fail_on", VIPS_FAIL_ON_ERROR,
		NULL) == 0) {
		errno = 0;
		if (vips_pngsave_target(thumbnail, target, NULL) == 0) {
			result = ARTWORK_THUMBNAIL_OK;
			goto done;
		}
	}
failed:
	/* PNG encoding drives the lazy decoder, so decode errors can surface here. */
	switch (errno) {
	case ENOSPC:
	case EIO:
	case ENOMEM:
	case EFBIG:
#ifdef EDQUOT
	case EDQUOT:
#endif
		break;
	default:
		result = ARTWORK_THUMBNAIL_UNUSABLE;
	}

done:
	if (result != 0 && error != NULL && error_size > 0) {
		const char *message = vips_error_buffer();
		if (message == NULL || message[0] == '\0') {
			message = "libvips thumbnail operation failed";
		}
		snprintf(error, error_size, "%s", message);
	}
	vips_error_clear();
	if (thumbnail != NULL) {
		g_object_unref(thumbnail);
	}
	if (target != NULL) {
		g_object_unref(target);
	}
	if (output_fd >= 0) {
		g_close(output_fd, NULL);
	}
	return result;
}
