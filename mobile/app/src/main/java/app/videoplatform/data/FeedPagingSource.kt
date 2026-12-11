package app.videoplatform.data

import androidx.paging.PagingSource
import androidx.paging.PagingState
import app.videoplatform.data.api.VideoPlatformApi
import app.videoplatform.data.api.VideoSummaryDto
import java.io.IOException
import retrofit2.HttpException

/**
 * Cursor-paged feed source.
 *
 * The key type is the opaque cursor rather than a page number, because the API
 * is keyset-paginated: offsets drift as videos are published underneath the
 * reader, so page 3 fetched twice would return overlapping and missing items.
 */
class FeedPagingSource(
    private val api: VideoPlatformApi,
    private val feed: Feed,
) : PagingSource<String, VideoSummaryDto>() {

    enum class Feed { HOME, SUBSCRIPTIONS }

    override suspend fun load(params: LoadParams<String>): LoadResult<String, VideoSummaryDto> {
        return try {
            val page = when (feed) {
                Feed.HOME -> api.homeFeed(limit = params.loadSize, cursor = params.key)
                Feed.SUBSCRIPTIONS -> api.subscriptionFeed(limit = params.loadSize, cursor = params.key)
            }

            LoadResult.Page(
                data = page.items,
                // Cursor paging only moves forward. Backward paging would need
                // a reverse cursor the API does not issue, and Paging handles
                // a null prevKey correctly.
                prevKey = null,
                nextKey = page.nextCursor,
            )
        } catch (e: IOException) {
            // Offline or a dropped connection — retryable, and Paging will
            // surface a retry affordance rather than an error screen.
            LoadResult.Error(e)
        } catch (e: HttpException) {
            LoadResult.Error(e)
        }
    }

    /**
     * Refreshing from a cursor is meaningless — the cursor points into a list
     * that is being rebuilt. Returning null restarts from the top, which is
     * what a pull-to-refresh should do anyway.
     */
    override fun getRefreshKey(state: PagingState<String, VideoSummaryDto>): String? = null
}
