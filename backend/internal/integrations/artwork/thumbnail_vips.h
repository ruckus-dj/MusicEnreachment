#ifndef MELOTROVE_THUMBNAIL_VIPS_H
#define MELOTROVE_THUMBNAIL_VIPS_H

#include <stddef.h>

/* Private staging/target failures must not mark the original unusable. */
enum artwork_thumbnail_result {
	ARTWORK_THUMBNAIL_OK = 0,
	ARTWORK_THUMBNAIL_ERROR = 1,
	ARTWORK_THUMBNAIL_UNUSABLE = 2,
};

int artwork_vips_thumbnail(const char *input_path, const char *output_path, int max_dimension, int check_png, char *error, size_t error_size);

#endif
