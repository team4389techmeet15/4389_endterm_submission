#include <gio/gio.h>
#include <cairo-pdf.h>
#include <pango/pangocairo.h>
#include <string.h>
#include "shell_linux.h"

static cairo_status_t al_receipt_stream(void *closure, const unsigned char *data, unsigned int length) {
    g_byte_array_append((GByteArray *)closure, data, length);
    return CAIRO_STATUS_SUCCESS;
}

// Renders a core-built receipt as selectable PDF text with embedded Unicode fonts.
int al_write_receipt_pdf(const char *text, const char *path) {
    if (!text || !path || strlen(text) > 32768) return 0;
    GByteArray *bytes = g_byte_array_new();
    cairo_surface_t *surface = cairo_pdf_surface_create_for_stream(al_receipt_stream, bytes, 420, 720);
    cairo_pdf_surface_set_metadata(surface, CAIRO_PDF_METADATA_TITLE, "Verity payment receipt");
    cairo_pdf_surface_set_metadata(surface, CAIRO_PDF_METADATA_AUTHOR, "Verity");
    cairo_t *cr = cairo_create(surface);
    PangoLayout *layout = pango_cairo_create_layout(cr);
    pango_layout_set_width(layout, 348 * PANGO_SCALE);
    pango_layout_set_wrap(layout, PANGO_WRAP_WORD_CHAR);
    PangoFontDescription *font = pango_font_description_from_string("Sans 10");
    gchar **lines = g_strsplit(text, "\n", -1);
    double y = 36;
    for (guint i = 0; lines[i]; i++) {
        pango_font_description_set_size(font, (i == 0 ? 24 : i == 1 ? 9 : 10) * PANGO_SCALE);
        pango_font_description_set_weight(font, i == 0 || g_str_has_prefix(lines[i], "Total:") ? PANGO_WEIGHT_BOLD : PANGO_WEIGHT_NORMAL);
        pango_layout_set_font_description(layout, font);
        pango_layout_set_text(layout, lines[i], -1);
        int width, height;
        pango_layout_get_size(layout, &width, &height);
        double h = (double)height / PANGO_SCALE;
        if (y + h > 678) { cairo_show_page(cr); y = 36; }
        if (g_str_has_prefix(lines[i], "Total:")) cairo_set_source_rgb(cr, 0.02, 0.48, 0.38);
        else if (i == 1) cairo_set_source_rgb(cr, 0.4, 0.43, 0.47);
        else cairo_set_source_rgb(cr, 0.12, 0.13, 0.15);
        cairo_move_to(cr, 36, y);
        pango_cairo_show_layout(cr, layout);
        y += h + (i == 0 ? 6 : 5);
    }
    g_strfreev(lines);
    pango_font_description_free(font);
    g_object_unref(layout);
    cairo_destroy(cr);
    cairo_surface_finish(surface);
    gboolean ok = cairo_surface_status(surface) == CAIRO_STATUS_SUCCESS;
    if (ok) {
        GFile *file = g_file_new_for_path(path);
        ok = g_file_replace_contents(file, (const char *)bytes->data, bytes->len, NULL, FALSE,
            G_FILE_CREATE_PRIVATE | G_FILE_CREATE_REPLACE_DESTINATION, NULL, NULL, NULL);
        g_object_unref(file);
    }
    cairo_surface_destroy(surface);
    g_byte_array_unref(bytes);
    return ok ? 1 : 0;
}
